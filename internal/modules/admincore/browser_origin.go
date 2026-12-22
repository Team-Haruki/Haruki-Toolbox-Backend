package admincore

import (
	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/gofiber/fiber/v3"
)

// RequireTrustedBrowserOrigin protects cookie-authenticated admin mutations.
func RequireTrustedBrowserOrigin(frontendURL string) fiber.Handler {
	allowed := api.TrustedBrowserOrigin(frontendURL)
	return func(c fiber.Ctx) error {
		switch c.Method() {
		case fiber.MethodGet, fiber.MethodHead, fiber.MethodOptions:
			return c.Next()
		}
		origins := c.Request().Header.PeekAll(fiber.HeaderOrigin)
		if allowed == "" || len(origins) != 1 || string(origins[0]) != allowed {
			return api.ErrorForbidden(c, "untrusted admin request origin")
		}
		return c.Next()
	}
}
