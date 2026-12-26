// Package userpasswordreset lets people recover their account and verify their
// address by mail. The backend begins every recovery itself, and Kratos asks it
// before a recovery signs anybody in. The codes that verify an address are the
// backend's own; Kratos only keeps the result. Kratos also tells the backend when
// somebody has changed their address or a way to sign in, so that a mail goes out.
package userpasswordreset

import (
	userauth "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userauth"
	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
)

func RegisterUserResetPasswordRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, turnstileVerifier harukiCloudflare.Verifier) {
	if apiHelper == nil || apiHelper.Router == nil {
		return
	}

	service := newRecoveryService(apiHelper)
	a := apiHelper.Router.Group("/api/user")
	a.Post("/reset-password/send", handleBeginRecovery(service, turnstileVerifier))
	a.Post("/reset-password", userauth.LegacyAuthDisabledHandler())
	// For every signed-in identity: most have no account of the Toolbox yet.
	signedIn, notBanned := apiHelper.SessionHandler.VerifySessionIdentity, userCoreModule.CheckIdentityNotBanned(apiHelper)
	a.Post("/me/email-verification/send", signedIn, notBanned, handleSendAddressCode(service, turnstileVerifier))
	a.Post("/me/email-verification/verify", signedIn, notBanned, handleVerifyAddress(service))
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
