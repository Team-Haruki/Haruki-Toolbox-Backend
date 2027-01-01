package adminoauth

import (
	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"

	"github.com/gofiber/fiber/v3"
)

func RegisterAdminOAuthClientRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, adminGroup fiber.Router, hydraConfig *harukiOAuth2.HydraConfig, requireReauth fiber.Handler) {
	oauthClients := adminGroup.Group("/oauth-clients", adminCoreModule.RequireAdmin(apiHelper))
	if oauth2Module.HydraOAuthManagementEnabled(hydraConfig) {
		oauthClients.Post("", adminCoreModule.RequireSuperAdmin(apiHelper), requireReauth, handleCreateHydraOAuthClient(apiHelper, hydraConfig))
		oauthClients.Get("", handleListHydraOAuthClients(apiHelper, hydraConfig))
		oauthClients.Get("/:client_id/authorizations", handleListHydraOAuthClientAuthorizations(apiHelper, hydraConfig))
		oauthClients.Get("/:client_id/statistics", handleGetHydraOAuthClientStatistics(apiHelper, hydraConfig))
		oauthClients.Get("/:client_id/audit-logs", handleListHydraOAuthClientAuditLogs(apiHelper, hydraConfig))
		oauthClients.Get("/:client_id/audit-summary", handleGetHydraOAuthClientAuditSummary(apiHelper, hydraConfig))
		oauthClients.Get("/:client_id/webhooks", handleListHydraOAuthClientWebhooks(apiHelper, hydraConfig))
		oauthClients.Post("/:client_id/webhooks", adminCoreModule.RequireSuperAdmin(apiHelper), requireReauth, handleCreateHydraOAuthClientWebhook(apiHelper, hydraConfig))
		oauthClients.Put("/:client_id/webhooks/:webhook_id", adminCoreModule.RequireSuperAdmin(apiHelper), requireReauth, handleUpdateHydraOAuthClientWebhook(apiHelper))
		oauthClients.Delete("/:client_id/webhooks/:webhook_id", adminCoreModule.RequireSuperAdmin(apiHelper), requireReauth, handleDeleteHydraOAuthClientWebhook(apiHelper))
		// These work through the grants of every user.
		bulk := harukiAPIHelper.RequestDeadline(harukiAPIHelper.AdminBulkTimeout)
		oauthClients.Post("/:client_id/revoke", bulk, adminCoreModule.RequireSuperAdmin(apiHelper), handleRevokeHydraOAuthClient(apiHelper, hydraConfig))
		oauthClients.Post("/:client_id/restore", adminCoreModule.RequireSuperAdmin(apiHelper), requireReauth, handleRestoreHydraOAuthClient(apiHelper, hydraConfig))
		oauthClients.Put("/:client_id", adminCoreModule.RequireSuperAdmin(apiHelper), requireReauth, handleUpdateHydraOAuthClient(apiHelper, hydraConfig))
		oauthClients.Put("/:client_id/active", bulk, adminCoreModule.RequireSuperAdmin(apiHelper), requireReauth, handleUpdateHydraOAuthClientActive(apiHelper, hydraConfig))
		oauthClients.Post("/:client_id/rotate-secret", adminCoreModule.RequireSuperAdmin(apiHelper), requireReauth, handleRotateHydraOAuthClientSecret(apiHelper, hydraConfig))
		oauthClients.Delete("/:client_id", bulk, adminCoreModule.RequireSuperAdmin(apiHelper), requireReauth, handleDeleteHydraOAuthClient(apiHelper, hydraConfig))
		return
	}
}
