package userauth

import (
	"net/http"
	"net/http/httptest"
	"testing"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/gofiber/fiber/v3"
)

func TestRegisterUserAuthRoutesAnswersGone(t *testing.T) {
	app := fiber.New()
	RegisterUserAuthRoutes(&harukiAPIHelper.HarukiToolboxRouterHelpers{Router: app})

	for _, path := range []string{"/api/user/login", "/api/user/register"} {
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
