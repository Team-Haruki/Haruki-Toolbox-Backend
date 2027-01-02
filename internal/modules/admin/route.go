package admin

import (
	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/gofiber/fiber/v3"
)

// RegisterAdminRoutes registers the routes of this module. ticketTriage says
// whether the startup configuration enables the first look at new tickets.
func RegisterAdminRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, adminGroup fiber.Router, ticketTriage bool) {
	registerAdminSelfRoutes(apiHelper, adminGroup)
	registerAdminConfigRoutes(apiHelper, adminGroup, ticketTriage)
}

func registerAdminConfigRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, adminGroup fiber.Router, ticketTriage bool) {
	cfg := adminGroup.Group("/config", adminCoreModule.RequireSuperAdmin(apiHelper))
	requireReauth := RequireRecentAdminReauth(apiHelper)
	// The route path and the admin JSON member keep their original spelling even
	// though the Go field is now AllowedKeys: both are the wire contract that
	// existing admin clients and the persisted Redis snapshot use.
	cfg.Get("/public-api-keys", handleGetPublicAPIAllowedKeys(apiHelper))
	cfg.Put("/public-api-keys", requireReauth, handleUpdatePublicAPIAllowedKeys(apiHelper))
	// Added for the MongoDB -> PostgreSQL cutover (flipping the read source had
	// to purge the game-data cache in the same step, because no cache key
	// records which datastore produced the body it holds); still the manual
	// way to drop every cached game-data body.
	cfg.Post("/game-data-cache/purge", requireReauth, handlePurgeGameDataCache(apiHelper))
	cfg.Get("/runtime", handleGetRuntimeConfig(apiHelper, ticketTriage))
	cfg.Put("/runtime", requireReauth, handleUpdateRuntimeConfig(apiHelper, ticketTriage))
}

func registerAdminSelfRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, adminGroup fiber.Router) {
	me := adminGroup.Group("/me", adminCoreModule.RequireAdmin(apiHelper))
	me.Get("/ticket-notifications", handleGetAdminTicketNotificationPreference(apiHelper))
	me.Put("/ticket-notifications", handleUpdateAdminTicketNotificationPreference(apiHelper))
	me.Post("/reauth", handleAdminReauth(apiHelper))
}
