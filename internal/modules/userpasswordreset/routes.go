// Package userpasswordreset lets people recover their account by mail. The
// backend begins every recovery itself, and Kratos asks it before a recovery
// signs anybody in. Kratos also tells it when somebody has changed their address
// or a way to sign in, so that a mail goes out.
package userpasswordreset

import (
	userauth "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userauth"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
)

func RegisterUserResetPasswordRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, turnstileVerifier harukiCloudflare.Verifier) {
	if apiHelper == nil || apiHelper.Router == nil {
		return
	}

	a := apiHelper.Router.Group("/api/user")
	a.Post("/reset-password/send", handleBeginRecovery(newRecoveryService(apiHelper), turnstileVerifier))
	a.Post("/reset-password", userauth.LegacyAuthDisabledHandler())
}

// RegisterRecoveryHookRoutes registers the endpoints that Kratos calls. Without
// a configured token there are none: Kratos then refuses every recovery for
// which it has to ask, and nobody is told about a change in the settings.
func RegisterRecoveryHookRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, config HookConfig) {
	if apiHelper == nil || apiHelper.Router == nil || !config.Enabled() {
		return
	}
	service := newRecoveryService(apiHelper)
	apiHelper.Router.Post(RecoveryHookPath, handleRecoveryHook(service, config))
	apiHelper.Router.Post(SettingsHookPath, handleSettingsHook(service, config))
}
