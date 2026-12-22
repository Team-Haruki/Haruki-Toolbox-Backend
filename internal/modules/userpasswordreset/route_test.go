package userpasswordreset

import (
	"net/http"
	"net/http/httptest"
	"testing"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/gofiber/fiber/v3"
)

func TestRegisterUserResetPasswordRoutesAnswersGone(t *testing.T) {
	app := fiber.New()
	RegisterUserResetPasswordRoutes(&harukiAPIHelper.HarukiToolboxRouterHelpers{Router: app})

	for _, path := range []string{"/api/user/reset-password/send", "/api/user/reset-password"} {
		req := httptest.NewRequest(http.MethodPost, path, nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test(%s) returned error: %v", path, err)
		}
		if resp.StatusCode != fiber.StatusGone {
			t.Fatalf("%s status = %d, want %d", path, resp.StatusCode, fiber.StatusGone)
		}
	}
}
