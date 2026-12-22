package userpasswordreset

import (
	userauth "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userauth"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
)

// RegisterUserResetPasswordRoutes keeps the former password reset addresses,
// which only point the caller to Kratos.
func RegisterUserResetPasswordRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) {
	if apiHelper == nil || apiHelper.Router == nil {
		return
	}

	a := apiHelper.Router.Group("/api/user")
	disabled := userauth.LegacyAuthDisabledHandler()
	a.Post("/reset-password/send", disabled)
	a.Post("/reset-password", disabled)
}
