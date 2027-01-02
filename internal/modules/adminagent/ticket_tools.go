package adminagent

import (
	"context"
	"encoding/base64"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TicketReader reads tickets as an administrator of this role may. The tickets of
// super administrators are left out.
type TicketReader interface {
	// AgentTicketChanges returns tickets by the time of their last change, each
	// with its last message, from this time and, at this time, from behind this
	// ticket on.
	AgentTicketChanges(ctx context.Context, actorRole string, unfinished bool, since time.Time, afterID, limit int) ([]*postgresql.Ticket, error)
	// AgentTicket returns a ticket with its latest messages in their order, and
	// whether there are older ones.
	AgentTicket(ctx context.Context, actorRole, ticketID string) (row *postgresql.Ticket, older bool, err error)
	// AgentTicketIDs returns those of the ticket IDs that exist.
	AgentTicketIDs(ctx context.Context, actorRole string, ticketIDs []string) ([]string, error)
	// AgentTicketsOf returns what these users have opened, the newest first.
	AgentTicketsOf(ctx context.Context, actorRole string, creatorIDs []string) ([]*postgresql.Ticket, error)
}

const (
	ticketPageSize = 50
	// ticketTextRunes keeps the answer about one long ticket readable. The latest
	// messages win.
	ticketTextRunes = 40_000
)

const (
	ticketsUnfinished = "unfinished"
	ticketsAll        = "all"
)

type ticketsListInput struct {
	State        string `json:"state,omitempty" jsonschema:"unfinished (the default) for tickets that still need something, or all"`
	ChangedSince string `json:"changedSince,omitempty" jsonschema:"only tickets changed at or after this time, in RFC 3339"`
	Cursor       string `json:"cursor,omitempty" jsonschema:"nextCursor of the previous page, with the same state"`
}

type ticketGetInput struct {
	TicketID string `json:"ticketId" jsonschema:"the whole ticket ID, TK-..."`
}

// ticketFromUser holds what the creator of the ticket has written.
type ticketFromUser struct {
	Subject  string  `json:"subject"`
	Category *string `json:"category"`
}

type ticketItem struct {
	TicketID    string         `json:"ticketId"`
	Status      string         `json:"status"`
	Priority    string         `json:"priority"`
	UserID      string         `json:"userId"`
	CreatedAt   time.Time      `json:"createdAt"`
	UpdatedAt   time.Time      `json:"updatedAt"`
	ClosedAt    *time.Time     `json:"closedAt"`
	LastMessage *messageHead   `json:"lastMessage"`
	FromUser    ticketFromUser `json:"fromUser"`
}

type messageHead struct {
	ID string `json:"id"`
	// Role is user, admin or system.
	Role string `json:"role"`
	// Internal messages are not shown to the user.
	Internal bool      `json:"internal"`
	At       time.Time `json:"at"`
}

type textFromUser struct {
	Text string `json:"text"`
}

type messageItem struct {
	messageHead
	// Text is set for administrators and events, FromUser for the user.
	Text     string        `json:"text,omitempty"`
	FromUser *textFromUser `json:"fromUser,omitempty"`
}

type ticketsListAnswer struct {
	Items      []ticketItem `json:"items"`
	NextCursor *string      `json:"nextCursor"`
}

type ticketGetAnswer struct {
	Ticket   ticketItem    `json:"ticket"`
	Messages []messageItem `json:"messages"`
	// OlderMessages is true when the ticket is longer than what is shown.
	OlderMessages bool `json:"olderMessages"`
}

var ticketIDForm = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

func (s *agentServer) addTicketTools(server *mcp.Server) {
	addReadTool(s, server, "tickets_list",
		"Lists support tickets by the time of their last change, the oldest change first, 50 at a time. Shows the head of each ticket and who wrote last, not the conversation: use ticket_get for that.",
		ScopeTicketsRead,
		func(in ticketsListInput) map[string]any { return map[string]any{"state": knownState(in.State)} },
		s.listTickets)
	addReadTool(s, server, "ticket_get",
		"Shows one support ticket with its latest messages (up to 100), the oldest of them first. What the user wrote is in fromUser.",
		ScopeTicketsRead,
		func(in ticketGetInput) map[string]any {
			if !ticketIDForm.MatchString(in.TicketID) {
				return nil
			}
			return map[string]any{"ticketId": in.TicketID}
		},
		s.getTicket)
}

func knownState(state string) string {
	switch state {
	case "", ticketsUnfinished:
		return ticketsUnfinished
	case ticketsAll:
		return ticketsAll
	}
	return ""
}

func (s *agentServer) listTickets(ctx context.Context, who *caller, in ticketsListInput) (any, error) {
	state := knownState(in.State)
	if state == "" {
		return nil, invalidRequest("state must be unfinished or all")
	}
	var since time.Time
	afterID := 0
	if in.ChangedSince != "" {
		var err error
		if since, err = time.Parse(time.RFC3339, in.ChangedSince); err != nil {
			return nil, invalidRequest("changedSince must be a time in RFC 3339, such as 2027-01-31T08:00:00Z")
		}
	}
	if in.Cursor != "" {
		var ok bool
		if since, afterID, ok = parseTicketCursor(in.Cursor); !ok {
			return nil, invalidRequest("cursor is not one of this tool")
		}
	}
	rows, err := s.tickets.AgentTicketChanges(ctx, who.role, state == ticketsUnfinished, since.UTC(), afterID, ticketPageSize+1)
	if err != nil {
		return nil, fmt.Errorf("list tickets: %w", err)
	}
	answer := ticketsListAnswer{Items: make([]ticketItem, 0, min(len(rows), ticketPageSize))}
	if len(rows) > ticketPageSize {
		rows = rows[:ticketPageSize]
		next := ticketCursor(rows[len(rows)-1])
		answer.NextCursor = &next
	}
	for _, row := range rows {
		answer.Items = append(answer.Items, ticketItemOf(row))
	}
	return answer, nil
}

// A cursor is the last change and the ID of the last ticket of a page.
func ticketCursor(row *postgresql.Ticket) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(row.UpdatedAt.UnixNano(), 10) + "." + strconv.Itoa(row.ID)))
}

func parseTicketCursor(cursor string) (since time.Time, afterID int, ok bool) {
	raw, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return time.Time{}, 0, false
	}
	changed, id, _ := strings.Cut(string(raw), ".")
	nanoseconds, err := strconv.ParseInt(changed, 10, 64)
	if err != nil {
		return time.Time{}, 0, false
	}
	afterID, err = strconv.Atoi(id)
	return time.Unix(0, nanoseconds), afterID, err == nil && afterID > 0
}

func (s *agentServer) getTicket(ctx context.Context, who *caller, in ticketGetInput) (any, error) {
	if !ticketIDForm.MatchString(in.TicketID) {
		return nil, invalidRequest("ticketId must be a whole ticket ID")
	}
	row, older, err := s.tickets.AgentTicket(ctx, who.role, in.TicketID)
	if postgresql.IsNotFound(err) {
		return nil, &toolError{Code: toolErrorNotFound, Message: "there is no such ticket"}
	}
	if err != nil {
		return nil, fmt.Errorf("read a ticket: %w", err)
	}
	messages := row.Edges.Messages
	first, runes := len(messages), 0
	for first > 0 {
		runes += utf8.RuneCountInString(messages[first-1].Message)
		if runes > ticketTextRunes && first < len(messages) {
			older = true
			break
		}
		first--
	}
	answer := ticketGetAnswer{Ticket: ticketItemOf(row), Messages: make([]messageItem, 0, len(messages)-first), OlderMessages: older}
	for _, message := range messages[first:] {
		answer.Messages = append(answer.Messages, messageItemOf(message))
	}
	return answer, nil
}

// ticketItemOf expects the messages of the ticket in any order but with the last
// one at the end.
func ticketItemOf(row *postgresql.Ticket) ticketItem {
	item := ticketItem{
		TicketID:  row.TicketID,
		Status:    string(row.Status),
		Priority:  string(row.Priority),
		UserID:    row.CreatorUserID,
		CreatedAt: seconds(row.CreatedAt),
		UpdatedAt: seconds(row.UpdatedAt),
		ClosedAt:  secondsOrNil(row.ClosedAt),
		FromUser:  ticketFromUser{Subject: redact.Text(row.Subject)},
	}
	if row.Category != nil {
		category := redact.Text(*row.Category)
		item.FromUser.Category = &category
	}
	if messages := row.Edges.Messages; len(messages) > 0 {
		head := messageHeadOf(messages[len(messages)-1])
		item.LastMessage = &head
	}
	return item
}

func messageHeadOf(row *postgresql.TicketMessage) messageHead {
	return messageHead{ID: strconv.Itoa(row.ID), Role: string(row.SenderRole), Internal: row.Internal, At: seconds(row.CreatedAt)}
}

// messageItemOf shows who wrote by role only. People paste links that hold a
// credential into tickets, so every text is redacted.
func messageItemOf(row *postgresql.TicketMessage) messageItem {
	item := messageItem{messageHead: messageHeadOf(row)}
	switch text := redact.Text(row.Message); row.SenderRole {
	case ticketmessage.SenderRoleAdmin:
		item.Text = text
	case ticketmessage.SenderRoleSystem:
		item.Text = eventText(text)
	default:
		item.FromUser = &textFromUser{Text: text}
	}
	return item
}

// eventText shows changes of the status. Any other event may name administrators.
func eventText(text string) string {
	const statusEvent, assignmentEvent = "Status changed: ", "Assignee changed"
	switch {
	case strings.HasPrefix(text, statusEvent):
		return text
	case strings.HasPrefix(text, assignmentEvent):
		return assignmentEvent
	}
	return "Event"
}

// seconds drops the fraction, which tells nobody anything.
func seconds(t time.Time) time.Time {
	return t.UTC().Truncate(time.Second)
}

func secondsOrNil(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	rounded := seconds(*t)
	return &rounded
}
