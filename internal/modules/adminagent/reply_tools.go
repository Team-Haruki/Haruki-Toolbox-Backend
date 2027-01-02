package adminagent

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"
	"unicode"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TicketReplier writes replies as the admin pages do, to the tickets that
// TicketReader shows.
type TicketReplier interface {
	// CheckAgentReply returns the status of the ticket and the one it would have
	// after the reply, or the error that SendAgentReply would have.
	CheckAgentReply(ctx context.Context, ticketID string, reply adminCoreModule.TicketReply) (now, after ticket.Status, err error)
	SendAgentReply(ctx context.Context, ticketID string, reply adminCoreModule.TicketReply) (*postgresql.TicketMessage, ticket.Status, error)
}

const (
	// maxReplies is what a person can still read before agreeing to it.
	maxReplies = 20
	// batchCheckedFor is how long after the check a batch can be sent, and
	// batchSentFor how long a repetition gets the results of the first time.
	batchCheckedFor = 30 * time.Minute
	batchSentFor    = 24 * time.Hour
)

// What becomes of a reply.
const (
	replyReady    = "ready"
	replySent     = "sent"
	replyChanged  = "changed"
	replyNotFound = "not_found"
	// replyFailed means that nothing was written.
	replyFailed = "failed"
	// replyUnknown means that the reply may be there. It is not sent again.
	replyUnknown = "unknown"
)

type replyInput struct {
	TicketID              string `json:"ticketId" jsonschema:"the whole ticket ID, TK-..."`
	ExpectedLastMessageID string `json:"expectedLastMessageId" jsonschema:"ID of the last message of the ticket, of whatever role, when the reply was written"`
	Text                  string `json:"text" jsonschema:"the whole reply as the user will read it, up to 4000 characters of plain text"`
	Status                string `json:"status,omitempty" jsonschema:"resolved or closed to set that as well, empty to leave the ticket waiting for the user"`
}

type repliesCheckInput struct {
	Replies []replyInput `json:"replies" jsonschema:"1 to 20 replies, each to another ticket"`
}

type repliesSendInput struct {
	CheckID string       `json:"checkId" jsonschema:"checkId of ticket_replies_check"`
	Replies []replyInput `json:"replies" jsonschema:"the replies exactly as they were checked, with their whole text"`
}

type checkedReply struct {
	TicketID string `json:"ticketId"`
	Result   string `json:"result"`
	// StatusNow is missing for a ticket that is not found, StatusAfter for every
	// reply that would not be sent.
	StatusNow   string `json:"statusNow,omitempty"`
	StatusAfter string `json:"statusAfter,omitempty"`
}

type repliesCheckAnswer struct {
	CheckID         string         `json:"checkId"`
	ValidForSeconds int            `json:"validForSeconds"`
	Replies         []checkedReply `json:"replies"`
}

type sentReply struct {
	TicketID string `json:"ticketId"`
	Result   string `json:"result"`
	// MessageID and Status are there for a reply that was sent.
	MessageID string `json:"messageId,omitempty"`
	Status    string `json:"status,omitempty"`
}

type repliesSendAnswer struct {
	// Repeated is true when nothing was sent now, because it was before.
	Repeated bool        `json:"repeated"`
	Replies  []sentReply `json:"replies"`
}

func (s *agentServer) addReplyTools(server *mcp.Server) {
	addReadTool(s, server, "ticket_replies_check",
		"Checks replies to support tickets and sends nothing. Says for each what would happen: ready, changed (the ticket has another last message: read it again) or not_found. The checkId is needed to send exactly these replies within 30 minutes, to tickets that still have the status shown here.",
		ScopeTicketsReply,
		func(in repliesCheckInput) map[string]any { return askedTickets(in.Replies) },
		s.checkReplies)
	yes := true
	addTool(s, server, &mcp.Tool{
		Name:        "ticket_replies_send",
		Description: "Sends replies that ticket_replies_check has just checked, as the administrator and by mail to each user. This cannot be undone. Results: sent, changed (another last message or status than at the check), not_found, failed (nothing was written) or unknown (it may have been written: read the ticket). A checkId is carried out once: the same call again only returns the first results.",
		Annotations: &mcp.ToolAnnotations{DestructiveHint: &yes, OpenWorldHint: &yes},
		// Claude Code then asks the person every time, whatever they have allowed.
		Meta: mcp.Meta{"anthropic/requiresUserInteraction": true},
	}, ScopeTicketsReply,
		func(in repliesSendInput) map[string]any { return askedTickets(in.Replies) },
		s.sendReplies)
}

func askedTickets(replies []replyInput) map[string]any {
	ids := make([]string, 0, maxReplies)
	for _, reply := range replies[:min(len(replies), maxReplies)] {
		if ticketIDForm.MatchString(reply.TicketID) {
			ids = append(ids, reply.TicketID)
		}
	}
	return map[string]any{"ticketIds": ids}
}

// repliesOf reads the input as replies of the owner of the token. The errors name
// the place and not the text.
func repliesOf(who *caller, in []replyInput) ([]adminCoreModule.TicketReply, error) {
	if len(in) == 0 || len(in) > maxReplies {
		return nil, invalidRequest(fmt.Sprintf("replies must hold 1 to %d replies", maxReplies))
	}
	replies := make([]adminCoreModule.TicketReply, len(in))
	for i, reply := range in {
		problem := ""
		last, err := strconv.Atoi(reply.ExpectedLastMessageID)
		switch {
		case !ticketIDForm.MatchString(reply.TicketID):
			problem = "ticketId must be a whole ticket ID"
		case slices.ContainsFunc(in[:i], func(earlier replyInput) bool { return earlier.TicketID == reply.TicketID }):
			problem = "the ticket has a reply in this batch already"
		case err != nil || last <= 0:
			problem = "expectedLastMessageId must be the ID of a message"
		case reply.Status != "" && reply.Status != string(ticket.StatusResolved) && reply.Status != string(ticket.StatusClosed):
			problem = "status must be empty, resolved or closed"
		case slices.ContainsFunc([]rune(reply.Text), hidden):
			problem = "text must not hold control characters or marks that change its direction"
		}
		if problem != "" {
			return nil, invalidReply(i, problem)
		}
		replies[i] = adminCoreModule.TicketReply{
			ActorUserID: who.token.UserID, ActorRole: who.role, Message: reply.Text,
			Status: ticket.Status(reply.Status), ExpectedLastMessageID: last,
		}
	}
	return replies, nil
}

func invalidReply(i int, problem string) error {
	return invalidRequest(fmt.Sprintf("reply %d: %s", i+1, problem))
}

// hidden reports characters that can make the person who agrees to a reply see
// another text than the user.
func hidden(r rune) bool {
	return unicode.IsControl(r) && r != '\n' && r != '\t' || unicode.Is(unicode.Bidi_Control, r)
}

// batch is what Redis keeps of replies that were checked. It holds no text.
type batch struct {
	// Content is the SHA-256 of the replies.
	Content string `json:"content"`
	// Statuses are those of the tickets when they were checked, in the order of the
	// replies: what a person agreed to is a reply to a ticket in this state.
	Statuses []ticket.Status `json:"statuses"`
	// Replies are the results, as soon as somebody has begun to send.
	Replies []sentReply `json:"replies,omitempty"`
}

func contentOf(replies []replyInput) string {
	content, _ := json.Marshal(replies) // strings only
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func (b batch) encode() string {
	encoded, _ := json.Marshal(b) // strings only
	return string(encoded)
}

func (s *agentServer) checkReplies(ctx context.Context, who *caller, in repliesCheckInput) (any, error) {
	replies, err := repliesOf(who, in.Replies)
	if err != nil {
		return nil, err
	}
	answer := repliesCheckAnswer{CheckID: uuid.NewString(), ValidForSeconds: int(batchCheckedFor.Seconds())}
	known := batch{Content: contentOf(in.Replies)}
	for i, reply := range replies {
		ticketID := in.Replies[i].TicketID
		now, after, err := s.replies.CheckAgentReply(ctx, ticketID, reply)
		checked := checkedReply{TicketID: ticketID, Result: replyReady, StatusNow: string(now), StatusAfter: string(after)}
		switch {
		case err == nil:
		case postgresql.IsNotFound(err):
			checked.Result = replyNotFound
		case errors.Is(err, adminCoreModule.ErrTicketChanged):
			checked.Result = replyChanged
		case errors.Is(err, adminCoreModule.ErrTicketReplyInvalid):
			return nil, invalidReply(i, err.Error())
		default:
			return nil, fmt.Errorf("check a reply: %w", err)
		}
		answer.Replies = append(answer.Replies, checked)
		known.Statuses = append(known.Statuses, now)
	}
	redis := s.limiter.redis
	key := redis.KeyBuilder().BuildAdminAgentBatchKey(who.token.ID, answer.CheckID)
	if err := redis.SetCache(ctx, key, known.encode(), batchCheckedFor); err != nil {
		return nil, &toolError{Code: toolErrorUnavailable}
	}
	return answer, nil
}

// sendReplies sends a batch that was checked, once. Before the first reply it
// stores that the outcome of all is unknown, and at the end the results. What ends
// in between leaves "unknown" for a repetition to find, never a second sending.
func (s *agentServer) sendReplies(ctx context.Context, who *caller, in repliesSendInput) (any, error) {
	// Nothing has been sent by the call that gets this, and a batch is never sent
	// twice.
	tryAgain := &toolError{Code: toolErrorUnavailable, Message: "call again with the same checkId and replies"}

	// The batches of an owner go one after the other, so that a repetition finds
	// the results of a first call that is still running. A ban of the owner waits
	// for this as well.
	release, err := s.tokens.db.LockUserMutations(ctx, who.token.UserID)
	if err != nil {
		harukiLogger.Warnf("Replies of agent token %s did not get their turn: %s", who.token.ID, redact.Cause(err))
		return nil, tryAgain
	}
	defer release()

	redis := s.limiter.redis
	key := redis.KeyBuilder().BuildAdminAgentBatchKey(who.token.ID, in.CheckID)
	var stored string
	found, err := redis.GetCache(ctx, key, &stored)
	if err != nil {
		return nil, tryAgain
	}
	var known batch
	if found {
		if err := json.Unmarshal([]byte(stored), &known); err != nil {
			return nil, fmt.Errorf("read a checked batch: %w", err)
		}
	}
	if !found || known.Content != contentOf(in.Replies) {
		return nil, &toolError{Code: toolErrorNotChecked, Message: "nothing was sent now: use ticket_replies_check on exactly these replies, and send them within 30 minutes"}
	}
	if known.Replies != nil {
		return repliesSendAnswer{Repeated: true, Replies: known.Replies}, nil
	}
	replies, err := repliesOf(who, in.Replies)
	if err != nil {
		return nil, err
	}

	retryAfter, err := s.limiter.takeReplies(ctx, who.token.UserID, len(replies))
	if err != nil {
		harukiLogger.Errorf("Failed to count replies of agent token %s: %s", who.token.ID, redact.Cause(err))
		return nil, tryAgain
	}
	if retryAfter > 0 {
		return nil, &toolError{
			Code: toolErrorRateLimited, RetryAfterSeconds: wholeSeconds(retryAfter),
			Message: fmt.Sprintf("nothing was sent: there can be %d replies an hour and %d a day", repliesPerHour, repliesPerDay),
		}
	}
	for _, reply := range in.Replies {
		known.Replies = append(known.Replies, sentReply{TicketID: reply.TicketID, Result: replyUnknown})
	}
	if begun, err := redis.ReplaceCacheStringIfValueMatches(ctx, key, stored, known.encode()); err != nil || !begun {
		harukiLogger.Errorf("Failed to begin with replies of agent token %s: %s", who.token.ID, redact.Cause(err))
		s.limiter.giveBackReplies(ctx, who.token.UserID, len(replies))
		return nil, tryAgain
	}

	unsent := 0
	for i, reply := range replies {
		reply.ExpectedStatus = known.Statuses[i]
		known.Replies[i] = s.sendReply(ctx, who, in.Replies[i].TicketID, reply)
		if result := known.Replies[i].Result; result != replySent && result != replyUnknown {
			unsent++
		}
	}
	s.limiter.giveBackReplies(ctx, who.token.UserID, unsent)
	ctx, cancel := harukiAPIHelper.CleanupContext(ctx)
	defer cancel()
	_ = redis.SetCache(ctx, key, known.encode(), batchSentFor) // it logs its errors
	return repliesSendAnswer{Replies: known.Replies}, nil
}

// sendReply sends one reply and leaves its audit entries.
func (s *agentServer) sendReply(ctx context.Context, who *caller, ticketID string, reply adminCoreModule.TicketReply) sentReply {
	var message *postgresql.TicketMessage
	var status ticket.Status
	// The token may have ended while the batch waited or while the replies before
	// this one were sent.
	refused, err := s.tokens.recheck(ctx, who.token.ID)
	if err == nil && refused == "" {
		message, status, err = s.replies.SendAgentReply(ctx, ticketID, reply)
	}

	result := sentReply{TicketID: ticketID, Result: replyFailed}
	switch {
	case refused != "":
	case err == nil:
		result = sentReply{TicketID: ticketID, Result: replySent, MessageID: strconv.Itoa(message.ID), Status: string(status)}
	case postgresql.IsNotFound(err):
		result.Result = replyNotFound
	case errors.Is(err, adminCoreModule.ErrTicketChanged):
		result.Result = replyChanged
	default:
		if errors.Is(err, adminCoreModule.ErrTicketReplyUnknown) {
			result.Result = replyUnknown
		}
		harukiLogger.Errorf("Reply of agent token %s to ticket %s: %s: %s", who.token.ID, ticketID, result.Result, redact.Cause(err))
	}

	written := map[string]any{"internal": false}
	if result.Result != replySent {
		s.auditReply(ctx, who, ticketID, adminCoreModule.AuditTicketReply, written, cmp.Or(refused, result.Result))
		return result
	}
	s.auditReply(ctx, who, ticketID, adminCoreModule.AuditTicketReply, written, "")
	if reply.Status != "" {
		s.auditReply(ctx, who, ticketID, adminCoreModule.AuditTicketStatus, map[string]any{"status": reply.Status}, "")
	}
	return result
}

// auditReply writes the entry that the admin pages would, marked as the work of
// the token.
func (s *agentServer) auditReply(ctx context.Context, who *caller, ticketID, action string, metadata map[string]any, reason string) {
	entry, targetType := who.entry, adminCoreModule.AuditTargetTicket
	entry.Action, entry.TargetType, entry.TargetID = action, &targetType, &ticketID
	maps.Copy(metadata, who.entry.Metadata)
	if reason != "" {
		entry.Result = harukiAPIHelper.SystemLogResultFailure
		metadata = adminCoreModule.AdminFailureMetadata(reason, metadata)
	}
	entry.Metadata = metadata
	s.audit(ctx, entry)
}
