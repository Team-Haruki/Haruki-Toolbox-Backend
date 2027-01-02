package adminusers

import (
	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"

	"github.com/gofiber/fiber/v3"
)

func RegisterAdminUserRoutes(
	apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers,
	adminGroup fiber.Router,
	hydraConfig *harukiOAuth2.HydraConfig,
	userDataBuilder harukiAPIHelper.UserDataBuilder,
	requireReauth fiber.Handler,
	avatarDir string,
) {
	users := adminGroup.Group("/users", adminCoreModule.RequireAdmin(apiHelper))

	users.Get("", handleListUsers(apiHelper))
	bulk := harukiAPIHelper.RequestDeadline(harukiAPIHelper.AdminBulkTimeout)
	users.Post("/batch-ban", bulk, handleBatchBanUsers(apiHelper))
	users.Post("/batch-unban", bulk, handleBatchUnbanUsers(apiHelper))
	users.Post("/batch-force-logout", bulk, handleBatchForceLogoutUsers(apiHelper))
	users.Post("/batch-role", bulk, adminCoreModule.RequireSuperAdmin(apiHelper), requireReauth, handleBatchUpdateUserRole(apiHelper))
	users.Post("/batch-allow-cn-mysekai", bulk, handleBatchUpdateUserAllowCNMysekai(apiHelper))
	users.Get("/ticket-notification-recipients", adminCoreModule.RequireSuperAdmin(apiHelper), handleListAdminTicketNotificationRecipients(apiHelper))
	users.Get("/:target_user_id/detail", handleGetUserDetail(apiHelper, userDataBuilder))
	users.Get("/:target_user_id/activity", handleGetUserActivity(apiHelper))
	users.Get("/:target_user_id/oauth-authorizations", handleListUserOAuthAuthorizations(apiHelper, hydraConfig))
	users.Post("/:target_user_id/revoke-oauth", requireReauth, handleRevokeUserOAuth(apiHelper, hydraConfig))
	users.Put("/:target_user_id/email", requireReauth, handleUpdateUserEmail(apiHelper))
	users.Put("/:target_user_id/allow-cn-mysekai", handleUpdateUserAllowCNMysekai(apiHelper))
	users.Put("/:target_user_id/ticket-notifications", adminCoreModule.RequireSuperAdmin(apiHelper), handleUpdateUserTicketNotificationPreference(apiHelper))
	users.Get("/:target_user_id/game-account-bindings", handleListUserGameAccountBindings(apiHelper))
	users.Put("/:target_user_id/game-account-bindings/:server/:game_user_id", requireReauth, handleUpsertUserGameAccountBinding(apiHelper))
	users.Delete("/:target_user_id/game-account-bindings/:server/:game_user_id", requireReauth, handleDeleteUserGameAccountBinding(apiHelper))
	users.Get("/:target_user_id/social-platform", handleGetUserSocialPlatform(apiHelper))
	users.Put("/:target_user_id/social-platform", requireReauth, handleUpsertUserSocialPlatform(apiHelper))
	users.Delete("/:target_user_id/social-platform", requireReauth, handleClearUserSocialPlatform(apiHelper))
	users.Get("/:target_user_id/connections", handleListUserConnections(apiHelper))
	users.Delete("/:target_user_id/connections/:connection_id", requireReauth, handleRevokeUserConnection(apiHelper))
	users.Get("/:target_user_id/authorized-social-platforms", handleListUserAuthorizedSocialPlatforms(apiHelper))
	users.Put("/:target_user_id/authorized-social-platforms/:platform_id", requireReauth, handleUpsertUserAuthorizedSocialPlatform(apiHelper))
	users.Delete("/:target_user_id/authorized-social-platforms/:platform_id", requireReauth, handleDeleteUserAuthorizedSocialPlatform(apiHelper))
	users.Post("/:target_user_id/ios-upload-code/regenerate", requireReauth, handleRegenerateUserIOSUploadCode(apiHelper))
	users.Delete("/:target_user_id/ios-upload-code", handleClearUserIOSUploadCode(apiHelper))
	users.Put("/:target_user_id/ban", handleBanUser(apiHelper))
	users.Put("/:target_user_id/unban", handleUnbanUser(apiHelper))
	// A distinct endpoint prevents a new frontend from invoking the old soft
	// delete implementation during a rolling upgrade or rollback.
	users.Delete("/:target_user_id/permanent", requireReauth, handleDeleteUser(apiHelper, hydraConfig, avatarDir))
	users.Delete("/:target_user_id", requireReauth, handleDeleteUser(apiHelper, hydraConfig, avatarDir))
	users.Post("/:target_user_id/restore", requireReauth, handleRestoreUser(apiHelper))
	users.Post("/:target_user_id/reset-password", requireReauth, handleResetUserPassword(apiHelper))
	users.Post("/:target_user_id/force-logout", handleForceLogoutUser(apiHelper))
	users.Get("/:target_user_id/role", handleGetUserRole(apiHelper))
	users.Put("/:target_user_id/role", adminCoreModule.RequireSuperAdmin(apiHelper), requireReauth, handleUpdateUserRole(apiHelper))
}
