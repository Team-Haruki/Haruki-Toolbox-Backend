package adminagent

import (
	"context"
	"errors"
	"maps"
	"strconv"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformPagination "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/pagination"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/adminagentrequest"

	"github.com/gofiber/fiber/v3"
)

const maxRequestPageSize = 200

// requestItem is a request for the administrator who decides on it. Every field
// is always there. Reason and Evidence are texts of the agent.
type requestItem struct {
	ID           string                          `json:"id"`
	Type         adminagentrequest.Type          `json:"type"`
	Target       schema.AdminAgentRequestTarget  `json:"target"`
	Facts        any                             `json:"facts"`
	Reason       string                          `json:"reason"`
	Evidence     *string                         `json:"evidence"`
	TicketIDs    []string                        `json:"ticketIds"`
	TokenName    string                          `json:"tokenName"`
	State        adminagentrequest.State         `json:"state"`
	ResultReason *adminagentrequest.ResultReason `json:"resultReason"`
	// StillMatches is set while the request waits: whether it could be carried
	// out now.
	StillMatches *bool      `json:"stillMatches"`
	CreatedAt    time.Time  `json:"createdAt"`
	ExpiresAt    time.Time  `json:"expiresAt"`
	DecidedAt    *time.Time `json:"decidedAt"`
	Note         *string    `json:"note"`
}

type requestList struct {
	Items      []requestItem `json:"items"`
	Page       int           `json:"page"`
	PageSize   int           `json:"pageSize"`
	Total      int           `json:"total"`
	TotalPages int           `json:"totalPages"`
	HasMore    bool          `json:"hasMore"`
}

// endedItemOf is the item of a request that no longer waits.
func endedItemOf(row *postgresql.AdminAgentRequest, now time.Time) requestItem {
	return requestItem{
		ID: strconv.Itoa(row.ID), Type: row.Type, Target: row.Target, Facts: (&presentState{}).facts(row.Type, row.Target.AdminAgentTarget),
		Reason: row.Reason, Evidence: row.Evidence, TicketIDs: row.TicketIds, TokenName: row.TokenName,
		State: stateOf(row, now), ResultReason: row.ResultReason, Note: row.Note,
		CreatedAt: seconds(row.CreatedAt), ExpiresAt: seconds(row.ExpiresAt), DecidedAt: secondsOrNil(row.DecidedAt),
	}
}

// waitingItems adds what the backend finds now about requests that wait.
func (s *requestService) waitingItems(ctx context.Context, actorID, actorRole string, now time.Time, rows []*postgresql.AdminAgentRequest) ([]requestItem, error) {
	targets := make([]schema.AdminAgentTarget, len(rows))
	for i, row := range rows {
		targets[i] = row.Target.AdminAgentTarget
	}
	current, err := s.presentState(ctx, targets...)
	if err != nil {
		return nil, err
	}
	if err := s.readUploads(ctx, current, targets); err != nil {
		return nil, err
	}
	items := make([]requestItem, len(rows))
	for i, row := range rows {
		matches := current.difference(actorID, actorRole, row.Type, row.Target) == ""
		items[i] = endedItemOf(row, now)
		items[i].Facts, items[i].StillMatches = current.facts(row.Type, targets[i]), &matches
	}
	return items, nil
}

func handleListRequests(requests *requestService) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, role, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		closed, ok := closedRequests(c.Query("state"))
		page, pageSize, err := platformPagination.ParsePageAndPageSize(c, 1, requestPageSize, maxRequestPageSize)
		if !ok || err != nil {
			return respondProblem(c, fiber.StatusBadRequest, codeInvalidRequest, "invalid state, page or page_size")
		}
		now := requests.now()
		rows, total, err := requests.list(c.Context(), userID, closed, now, page, pageSize)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to list agent requests")
		}
		items := make([]requestItem, 0, len(rows))
		if closed {
			for _, row := range rows {
				items = append(items, endedItemOf(row, now))
			}
		} else if items, err = requests.waitingItems(c.Context(), userID, role, now, rows); err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to read the accounts of agent requests")
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "success", &requestList{
			Items: items, Page: page, PageSize: pageSize, Total: total,
			TotalPages: platformPagination.CalculateTotalPages(total, pageSize),
			HasMore:    platformPagination.HasMoreByOffset(page, pageSize, total),
		})
	}
}

// auditDecision writes what has become of an attempt to decide on a request. row
// is nil when there is no such request.
func auditDecision(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, action string, row *postgresql.AdminAgentRequest, refused string) {
	requestID, result, metadata := "", harukiAPIHelper.SystemLogResultSuccess, map[string]any{}
	if row != nil {
		requestID, metadata = strconv.Itoa(row.ID), requestMetadata(row)
	}
	if refused != "" {
		result, metadata = harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(refused, metadata)
		if row != nil && row.ResultReason != nil {
			metadata["resultReason"] = *row.ResultReason
		}
	}
	adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, auditTargetRequest, requestID, result, metadata)
}

func handleApproveRequest(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, requests *requestService) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, role, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		row, change, err := requests.approve(c.Context(), userID, role, c.Params("request_id"))
		refuse := func(reason string) { auditDecision(c, apiHelper, auditRequestApprove, row, reason) }
		switch {
		case errors.Is(err, errRequestNotFound):
			refuse(codeRequestNotFound)
			return respondProblem(c, fiber.StatusNotFound, codeRequestNotFound, err.Error())
		case errors.Is(err, errRequestFailed):
			refuse(codeRequestFailed)
			harukiAPIHelper.SetErrorCause(c, err)
			return respondProblem(c, fiber.StatusInternalServerError, codeRequestFailed, errRequestFailed.Error())
		case errors.Is(err, errRequestNotPending):
			refuse(codeRequestNotPending)
			return respondProblem(c, fiber.StatusConflict, codeRequestNotPending, err.Error())
		case errors.Is(err, errRequestChanged):
			refuse(codeRequestChanged)
			return respondProblem(c, fiber.StatusConflict, codeRequestChanged, err.Error())
		case errors.Is(err, errAccountBusy): // the request still waits
			refuse("account_busy")
			return harukiAPIHelper.ErrorServiceUnavailable(c, errAccountBusy.Error())
		case err != nil:
			refuse("unknown_result")
			return harukiAPIHelper.ErrorInternal(c, err, "failed to approve the agent request")
		}
		metadata := viaRequest(row)
		maps.Copy(metadata, change.metadata)
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, change.action, change.targetType, change.targetID, harukiAPIHelper.SystemLogResultSuccess, metadata)
		auditDecision(c, apiHelper, auditRequestApprove, row, "")
		item := endedItemOf(row, requests.now())
		return harukiAPIHelper.Responses.SuccessResponse(c, "agent request carried out", &item)
	}
}

func handleRejectRequest(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, requests *requestService) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, _, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		var payload struct {
			Note string `json:"note"`
		}
		if len(c.Body()) > 0 {
			err = c.Bind().Body(&payload)
		}
		note, ok := plainText(payload.Note, maxNoteRunes)
		if err != nil || !ok {
			return respondProblem(c, fiber.StatusBadRequest, codeInvalidRequest, "note must be at most 500 characters, without control characters other than line breaks")
		}
		row, err := requests.reject(c.Context(), userID, c.Params("request_id"), note)
		switch {
		case errors.Is(err, errRequestNotFound):
			auditDecision(c, apiHelper, auditRequestReject, nil, codeRequestNotFound)
			return respondProblem(c, fiber.StatusNotFound, codeRequestNotFound, err.Error())
		case errors.Is(err, errRequestNotPending):
			auditDecision(c, apiHelper, auditRequestReject, row, codeRequestNotPending)
			return respondProblem(c, fiber.StatusConflict, codeRequestNotPending, err.Error())
		case err != nil:
			return harukiAPIHelper.ErrorInternal(c, err, "failed to reject the agent request")
		}
		auditDecision(c, apiHelper, auditRequestReject, row, "")
		item := endedItemOf(row, requests.now())
		return harukiAPIHelper.Responses.SuccessResponse(c, "agent request rejected", &item)
	}
}
