package userauth

import (
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
)

// RegisterUserAuthRoutes keeps the former login and registration addresses,
// which only point the caller to Kratos.
func RegisterUserAuthRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) {
	disabled := LegacyAuthDisabledHandler()
	apiHelper.Router.Post("/api/user/login", disabled)
	apiHelper.Router.Post("/api/user/register", disabled)
}
