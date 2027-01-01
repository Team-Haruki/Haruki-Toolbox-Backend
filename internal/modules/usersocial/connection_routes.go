package usersocial

import (
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"

	"github.com/gofiber/fiber/v3"
)

// connectionHandlers serve the user's page of connections: which QQ numbers and
// bot users may read which of their game accounts. The rules are in
// internal/platform/connections.
type connectionHandlers struct {
	api      *api.HarukiToolboxRouterHelpers
	verifier cloudflare.Verifier
	bots     BotLinks
}

// registerConnectionRoutes adds /api/user/:toolbox_user_id/connections. Looking
// at a connection and ending one need no verified email address.
func registerConnectionRoutes(apiHelper *api.HarukiToolboxRouterHelpers, verifier cloudflare.Verifier, bots BotLinks) {
	h := &connectionHandlers{api: apiHelper, verifier: verifier, bots: bots}
	h.register(apiHelper.Router.Group("/api/user/:toolbox_user_id/connections",
		usercore.RouteHandlers(usercore.RequireAuthenticatedSelf(apiHelper, "toolbox_user_id"), h.loadPolicy)...))
}

func (h *connectionHandlers) register(base fiber.Router) {
	base.Get("/", h.list)
	base.Get("/link-requests/current", h.requireEnabled, h.currentRequest)
	base.Delete("/link-requests/current", h.requireEnabled, h.cancelRequest)
	base.Post("/link-requests", h.requireEnabled, requireVerifiedEmail, h.createRequest)
	base.Post("/link-requests/current/confirm", h.requireEnabled, requireVerifiedEmail, h.confirmRequest)
	base.Post("/qq", h.requireEnabled, requireVerifiedEmail, h.connectQQ)
	base.Post("/qq/send-code", h.requireEnabled, requireVerifiedEmail, h.sendQQCode)
	base.Post("/qq/verify", h.requireEnabled, requireVerifiedEmail, h.verifyQQ)
	base.Patch("/:id", h.requireEnabled, requireVerifiedEmail, h.change)
	base.Delete("/:id", h.requireEnabled, h.revoke)
}

type policyLocal struct{}

func (h *connectionHandlers) loadPolicy(c fiber.Ctx) error {
	policy, err := connections.LoadPolicy(c.Context(), h.api)
	if err != nil {
		return unavailable(c, err)
	}
	c.Locals(policyLocal{}, policy)
	return c.Next()
}

// currentPolicy is off when loadPolicy has not run.
func currentPolicy(c fiber.Ctx) connections.Policy {
	policy, _ := c.Locals(policyLocal{}).(connections.Policy)
	return policy
}

func (h *connectionHandlers) requireEnabled(c fiber.Ctx) error {
	if !currentPolicy(c).EnabledFor(c.Params("toolbox_user_id")) {
		return refuse(c, fiber.StatusForbidden, "connections_not_enabled", "connections are not enabled")
	}
	return c.Next()
}

func requireVerifiedEmail(c fiber.Ctx) error {
	if !usercore.IsCurrentUserEmailVerified(c) {
		return refuse(c, fiber.StatusForbidden, "email_not_verified", "email must be verified first")
	}
	return c.Next()
}
