package usersocial

import (
	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
)

func RegisterUserSocialRoutes(
	apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers,
	turnstileVerifier harukiCloudflare.Verifier,
	botVerifyConfig BotVerifyConfig,
	botLinks BotLinks,
) {
	social := apiHelper.Router.Group("/api/user/:toolbox_user_id/social-platform", userCoreModule.RouteHandlers(userCoreModule.RequireAuthenticatedSelf(apiHelper, "toolbox_user_id"))...)
	requireVerifiedEmail := userCoreModule.RequireVerifiedEmail()

	social.Post("/send-qq-mail", requireVerifiedEmail, handleSendQQMail(apiHelper, turnstileVerifier))
	social.Post("/verify-qq-mail", requireVerifiedEmail, handleVerifyQQMail(apiHelper))
	social.Delete("/clear", handleClearSocialPlatform(apiHelper))

	registerConnectionRoutes(apiHelper, turnstileVerifier, botLinks)

	// The browser endpoints that issued the codes for this one are removed, so
	// it finds no open challenge any more. It stays, unchanged, until its
	// removal is agreed with those who call it.
	apiHelper.Router.Post("/api/verify-social-platform", handleVerifySocialPlatform(apiHelper, botVerifyConfig))
}
