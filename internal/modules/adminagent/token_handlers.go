package adminagent

import (
	"errors"
	"strings"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"

	"github.com/gofiber/fiber/v3"
)

// Error codes of /api/admin/agent, in updatedData.code. A server error has none.
const (
	codeInvalidRequest    = "invalid_request"
	codeAgentNotAllowed   = "agent_not_allowed"
	codeTokenNotFound     = "token_not_found"
	codeTokenLimitReached = "token_limit_reached"
	codeRequestNotFound   = "request_not_found"
	codeRequestNotPending = "request_not_pending"
	codeRequestChanged    = "request_changed"
	codeRequestFailed     = "request_failed"
)

type problem struct {
	Code string `json:"code"`
}

func respondProblem(c fiber.Ctx, status int, code, message string) error {
	return harukiAPIHelper.Responses.UpdatedDataResponse(c, status, message, &problem{Code: code})
}

// tokenItem is a token without the token itself. Every field is always there.
type tokenItem struct {
	ID         string      `json:"id"`
	Name       string      `json:"name"`
	Scopes     []string    `json:"scopes"`
	CreatedAt  time.Time   `json:"createdAt"`
	ExpiresAt  time.Time   `json:"expiresAt"`
	LastUsedAt *time.Time  `json:"lastUsedAt"`
	Status     tokenStatus `json:"status"`
}

type createdToken struct {
	tokenItem
	Token string `json:"token"`
}

type tokenList struct {
	Items        []tokenItem `json:"items"`
	MaxActive    int         `json:"maxActive"`
	LifetimeDays int         `json:"lifetimeDays"`
	Scopes       []Scope     `json:"scopes"`
}

func itemOf(row *postgresql.AdminAgentToken, now time.Time) tokenItem {
	item := tokenItem{
		ID:        row.ID,
		Name:      row.Name,
		Scopes:    row.Scopes,
		CreatedAt: row.CreatedAt.UTC(),
		ExpiresAt: row.ExpiresAt.UTC(),
		Status:    statusOf(row, now),
	}
	if row.LastUsedAt != nil {
		used := row.LastUsedAt.UTC()
		item.LastUsedAt = &used
	}
	return item
}

// RegisterAdminRoutes registers the pages of the administrator for the tokens and
// for what the agent proposes. Without somebody who may have tokens there are no
// such routes.
func RegisterAdminRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, adminGroup fiber.Router, config Config, requireReauth fiber.Handler) {
	if !config.Enabled() {
		return
	}
	tokens := newTokenService(apiHelper, config)
	agent := adminGroup.Group("/agent", adminCoreModule.RequireAdmin(apiHelper), requireAllowed(config))
	agent.Get("/tokens", handleListTokens(tokens))
	agent.Post("/tokens", requireReauth, handleCreateToken(apiHelper, tokens))
	agent.Delete("/tokens/:token_id", handleRevokeToken(apiHelper, tokens))
	requests := newRequestService(apiHelper)
	agent.Get("/requests", handleListRequests(requests))
	agent.Post("/requests/:request_id/approve", requireReauth, handleApproveRequest(apiHelper, requests))
	agent.Post("/requests/:request_id/reject", handleRejectRequest(apiHelper, requests))
}

func newTokenService(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, config Config) *tokenService {
	return &tokenService{db: apiHelper.DBManager.DB, config: config, now: time.Now}
}

// requireAllowed turns everybody away who is not a super administrator in the
// configured list. The admin pages ask on behalf of every administrator to
// decide what to show, so this leaves no audit entry.
func requireAllowed(config Config) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, role, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		if role != adminCoreModule.RoleSuperAdmin || !config.allows(userID) {
			return respondNotAllowed(c)
		}
		return c.Next()
	}
}

func respondNotAllowed(c fiber.Ctx) error {
	return respondProblem(c, fiber.StatusForbidden, codeAgentNotAllowed, "this administrator may not use the support agent")
}

func handleListTokens(tokens *tokenService) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, _, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		rows, err := tokens.list(c.Context(), userID)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to list agent tokens")
		}
		now := tokens.now()
		items := make([]tokenItem, 0, len(rows))
		for _, row := range rows {
			items = append(items, itemOf(row, now))
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "success", &tokenList{
			Items: items, MaxActive: maxActiveTokens, LifetimeDays: tokenLifetimeDays, Scopes: scopes,
		})
	}
}

func handleCreateToken(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, tokens *tokenService) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, _, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		c.Set(fiber.HeaderCacheControl, "no-store")
		refuse := func(reason string) {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, auditTokenCreate, auditTargetToken, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(reason, nil))
		}
		var payload struct {
			Name   string   `json:"name"`
			Scopes []string `json:"scopes"`
		}
		if err := c.Bind().Body(&payload); err != nil {
			refuse(codeInvalidRequest)
			return respondProblem(c, fiber.StatusBadRequest, codeInvalidRequest, "invalid request payload")
		}
		row, token, err := tokens.create(c.Context(), userID, payload.Name, payload.Scopes)
		switch {
		case errors.Is(err, errInvalidToken):
			refuse(codeInvalidRequest)
			return respondProblem(c, fiber.StatusBadRequest, codeInvalidRequest, err.Error())
		case errors.Is(err, errTokenLimit):
			refuse(codeTokenLimitReached)
			return respondProblem(c, fiber.StatusConflict, codeTokenLimitReached, "revoke an active token first")
		case errors.Is(err, errNotAllowed):
			// Was still allowed when the request came in.
			refuse(codeAgentNotAllowed)
			return respondNotAllowed(c)
		case err != nil:
			refuse("create_failed")
			return harukiAPIHelper.ErrorInternal(c, err, "failed to create an agent token")
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, auditTokenCreate, auditTargetToken, row.ID, harukiAPIHelper.SystemLogResultSuccess, map[string]any{
			"name": row.Name, "scopes": row.Scopes, "expiresAt": row.ExpiresAt.UTC(),
		})
		return harukiAPIHelper.Responses.SuccessResponse(c, "agent token created", &createdToken{tokenItem: itemOf(row, tokens.now()), Token: token})
	}
}

func handleRevokeToken(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, tokens *tokenService) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, _, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		// The ID is a part of the request, which Fiber reuses after the answer.
		row, changed, err := tokens.revoke(c.Context(), userID, strings.Clone(c.Params("token_id")))
		if errors.Is(err, errTokenNotFound) {
			return respondProblem(c, fiber.StatusNotFound, codeTokenNotFound, "agent token not found")
		}
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to revoke the agent token")
		}
		if changed {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, auditTokenRevoke, auditTargetToken, row.ID, harukiAPIHelper.SystemLogResultSuccess, map[string]any{"name": row.Name})
		}
		item := itemOf(row, tokens.now())
		return harukiAPIHelper.Responses.SuccessResponse(c, "agent token revoked", &item)
	}
}
