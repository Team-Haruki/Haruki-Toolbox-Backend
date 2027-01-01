package harukibotneo

import (
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/gofiber/fiber/v3"
)

func handleGetStatus(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, appsEnabled bool) fiber.Handler {
	return func(c fiber.Ctx) error {
		resp := registrationStatusResponse{Enabled: apiHelper.BotRegistrationEnabled, AppsEnabled: appsEnabled}
		return harukiAPIHelper.Responses.SuccessResponse(c, "ok", &resp)
	}
}
