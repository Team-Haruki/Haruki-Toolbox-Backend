package userprivateapi

import harukiApiHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

func RegisterUserPrivateAPIRoutes(apiHelper *harukiApiHelper.HarukiToolboxRouterHelpers) {
	privateAPI := apiHelper.Router.Group("/api/private", ValidateUserPermission(apiHelper))

	privateAPI.Get("/game-data/:server/:data_type/:user_id", handleGetPrivateData(apiHelper))
	privateAPI.Get("/game-binding", handleGetGameBindings(apiHelper))

	privateAPI.Post("/connection-links/claim", handleClaimLinkCode(apiHelper))
	privateAPI.Post("/connections/confirm-legacy", handleConfirmLegacyGrants(apiHelper))
	privateAPI.Get("/connections", handleListIdentityConnections(apiHelper))
	privateAPI.Post("/connections/disconnect", handleDisconnectIdentity(apiHelper))
}
