package adminagent

import (
	"context"
	"fmt"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/riskevent"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

const (
	auditTokenCreate = "admin.agent.token.create"
	auditTokenRevoke = "admin.agent.token.revoke"
	auditTokenRefuse = "admin.agent.token.refuse"

	auditRequestCreate  = "admin.agent.request.create"
	auditRequestApprove = "admin.agent.request.approve"
	auditRequestReject  = "admin.agent.request.reject"

	auditTargetToken   = "admin_agent_token"
	auditTargetRequest = "admin_agent_request"
)

const (
	// A token that is refused this often within the window is in use somewhere
	// its owner does not know of, or in a program that never stops trying.
	refusalRiskThreshold = 20
	refusalRiskWindow    = 10 * time.Minute

	riskEventSource = "admin_agent"
)

// viaAgent marks an audit entry as the work of a token. The actor of the entry
// is the owner of the token.
func viaAgent(row *postgresql.AdminAgentToken) map[string]any {
	return map[string]any{"tokenId": row.ID, "tokenName": row.Name}
}

// viaRequest marks an audit entry as coming from a request of the agent.
func viaRequest(row *postgresql.AdminAgentRequest) map[string]any {
	return map[string]any{
		"viaAgent":       map[string]any{"tokenId": row.TokenID, "tokenName": row.TokenName},
		"agentRequestID": row.ID,
	}
}

// requestMetadata is for the entries about a request itself. The texts of the
// agent stay in the request.
func requestMetadata(row *postgresql.AdminAgentRequest) map[string]any {
	metadata := viaRequest(row)
	metadata["type"], metadata["target"] = row.Type, row.Target.AdminAgentTarget
	return metadata
}

// actAsOwner makes the owner of the token the actor of the audit entries of this
// request.
func actAsOwner(c fiber.Ctx, row *postgresql.AdminAgentToken) {
	c.Locals("userID", row.UserID)
	if owner := row.Edges.User; owner != nil {
		c.Locals("userRole", adminCoreModule.NormalizeRole(string(owner.Role)))
	}
}

// auditRefusal notes that a token was refused. Anybody can send tokens, so there
// is one entry a minute for each reason and known token, and one for each reason
// for all that are unknown.
func auditRefusal(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, row *postgresql.AdminAgentToken, reason string, now time.Time) {
	tokenID := ""
	metadata := adminCoreModule.AdminFailureMetadata(reason, nil)
	if row != nil {
		tokenID = row.ID
		metadata["viaAgent"] = viaAgent(row)
		actAsOwner(c, row)
		countRefusal(c.Context(), apiHelper, row, c.IP(), reason, now)
	}
	if !adminCoreModule.AdmitDeniedAudit(c.Context(), apiHelper, auditTargetToken+":"+tokenID, reason) {
		return
	}
	adminCoreModule.WriteAdminAuditLog(c, apiHelper, auditTokenRefuse, auditTargetToken, tokenID, harukiAPIHelper.SystemLogResultFailure, metadata)
}

// countRefusal writes one risk event when a token is refused again and again.
func countRefusal(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, row *postgresql.AdminAgentToken, ip, reason string, now time.Time) {
	redis := apiHelper.DBManager.Redis
	if redis == nil || redis.Redis == nil {
		return
	}
	count, err := redis.IncrementWithTTL(ctx, redis.KeyBuilder().BuildAdminAgentRefusalKey(row.ID), refusalRiskWindow)
	if err != nil || count != refusalRiskThreshold {
		return // IncrementWithTTL has logged the error
	}
	ctx, cancel := harukiAPIHelper.CleanupContext(ctx)
	defer cancel()
	err = apiHelper.DBManager.DB.RiskEvent.Create().
		SetEventTime(now.UTC()).
		SetSeverity(riskevent.SeverityHigh).
		SetSource(riskEventSource).
		SetTargetUserID(row.UserID).
		SetIP(ip).
		SetAction(auditTokenRefuse).
		SetReason(fmt.Sprintf("agent token refused %d times within %s", refusalRiskThreshold, refusalRiskWindow)).
		SetMetadata(map[string]any{"viaAgent": viaAgent(row), "reason": reason}).
		Exec(ctx)
	if err != nil {
		harukiLogger.Errorf("Failed to write a risk event for agent token %s: %v", row.ID, err)
	}
}
