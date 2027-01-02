package adminagent

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/adminagentrequest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const requestPageSize = 50

const (
	requestsPending = "pending"
	requestsClosed  = "closed"
)

type actionRequestInput struct {
	Type      string                  `json:"type" jsonschema:"clear_qq_binding, delete_bot_grant, reassign_game_account, unbind_game_account or set_cn_mysekai_upload"`
	Target    schema.AdminAgentTarget `json:"target" jsonschema:"the fields of this type and no others"`
	Reason    string                  `json:"reason" jsonschema:"why this is to be done, up to 500 characters of plain text"`
	Evidence  string                  `json:"evidence,omitempty" jsonschema:"how it is known that the user may ask for this, up to 2000 characters of plain text; needed for the game account types"`
	TicketIDs []string                `json:"ticketIds,omitempty" jsonschema:"up to 10 whole ticket IDs this is about"`
}

type actionRequestsListInput struct {
	State string `json:"state,omitempty" jsonschema:"pending (the default) for requests that wait for a decision, or closed"`
}

// proposedItem is a request as the agent sees it: without the names and other
// texts that users have chosen.
type proposedItem struct {
	RequestID string                  `json:"requestId"`
	Type      adminagentrequest.Type  `json:"type"`
	Target    schema.AdminAgentTarget `json:"target"`
	TicketIDs []string                `json:"ticketIds"`
	State     adminagentrequest.State `json:"state"`
	// ResultReason says why a request ended as changed or failed.
	ResultReason *adminagentrequest.ResultReason `json:"resultReason"`
	// Note is what the administrator has written when rejecting it.
	Note      *string    `json:"note"`
	CreatedAt time.Time  `json:"createdAt"`
	ExpiresAt time.Time  `json:"expiresAt"`
	DecidedAt *time.Time `json:"decidedAt"`
}

type actionRequestsListAnswer struct {
	Items []proposedItem `json:"items"`
	// Total counts those that are not shown too.
	Total int `json:"total"`
}

func (s *agentServer) addRequestTools(server *mcp.Server) {
	no := false
	addTool(s, server, &mcp.Tool{Name: "action_request", Annotations: &mcp.ToolAnnotations{DestructiveHint: &no, OpenWorldHint: &no}, Description: "Proposes one change to an account. It changes nothing: the administrator sees the proposal in the admin pages and approves or rejects it within 72 hours. " +
		"clear_qq_binding {userId, qq} also removes all bot grants of the user. delete_bot_grant {userId, grantId} removes one. reassign_game_account {server, gameUserId, fromUserId, toUserId} moves a game account to another user. " +
		"unbind_game_account {server, gameUserId, userId} removes its binding. set_cn_mysekai_upload {userId, allow} switches uploads of CN MySekai data. Up to 20 a day, one at a time for the same target.",
	}, ScopeRequestsCreate,
		func(in actionRequestInput) map[string]any {
			if !validTarget(adminagentrequest.Type(in.Type), in.Target) {
				return nil
			}
			return map[string]any{"type": in.Type, "target": in.Target}
		},
		s.requestAction)
	addReadTool(s, server, "action_requests_list",
		"Shows what has become of the changes that were proposed to this administrator, the newest 50 first.",
		ScopeRequestsCreate,
		func(in actionRequestsListInput) map[string]any {
			if _, ok := closedRequests(in.State); !ok {
				return nil
			}
			return map[string]any{"state": in.State}
		},
		func(ctx context.Context, who *caller, in actionRequestsListInput) (any, error) {
			closed, ok := closedRequests(in.State)
			if !ok {
				return nil, invalidRequest("state must be pending or closed")
			}
			rows, total, err := s.requests.list(ctx, who.token.UserID, closed, s.now(), 1, requestPageSize)
			if err != nil {
				return nil, fmt.Errorf("list requests: %w", err)
			}
			answer := actionRequestsListAnswer{Items: make([]proposedItem, 0, len(rows)), Total: total}
			for _, row := range rows {
				answer.Items = append(answer.Items, s.proposedItemOf(row))
			}
			return answer, nil
		})
}

// closedRequests reads the state by which requests are listed.
func closedRequests(state string) (closed, ok bool) {
	return state == requestsClosed, state == "" || state == requestsPending || state == requestsClosed
}

func (s *agentServer) requestAction(ctx context.Context, who *caller, in actionRequestInput) (any, error) {
	row, err := s.requests.create(ctx, who.token, who.role, in, s.tickets)
	if err != nil {
		return nil, err
	}
	entry := who.entry
	targetType, targetID := auditTargetRequest, strconv.Itoa(row.ID)
	entry.Action, entry.Result = auditRequestCreate, harukiAPIHelper.SystemLogResultSuccess
	entry.TargetType, entry.TargetID, entry.Metadata = &targetType, &targetID, requestMetadata(row)
	s.audit(ctx, entry)
	return s.proposedItemOf(row), nil
}

func (s *agentServer) proposedItemOf(row *postgresql.AdminAgentRequest) proposedItem {
	item := proposedItem{
		RequestID: strconv.Itoa(row.ID), Type: row.Type, Target: row.Target.AdminAgentTarget, TicketIDs: row.TicketIds,
		State: stateOf(row, s.now()), ResultReason: row.ResultReason,
		CreatedAt: seconds(row.CreatedAt), ExpiresAt: seconds(row.ExpiresAt), DecidedAt: secondsOrNil(row.DecidedAt),
	}
	if row.Note != nil {
		note := redact.Text(*row.Note)
		item.Note = &note
	}
	return item
}
