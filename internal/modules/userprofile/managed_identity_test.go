package userprofile

import (
	"net/http"
	"net/http/httptest"
	"testing"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/gofiber/fiber/v3"
)

func TestRegisterUserProfileRoutesAnswersGoneForChangePassword(t *testing.T) {
	app := fiber.New()
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{Router: app, SessionHandler: harukiAPIHelper.NewSessionHandler(nil, "")}
	RegisterUserProfileRoutes(helper, Config{})

	req := httptest.NewRequest(http.MethodPut, "/api/user/u-1/change-password", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusGone {
		t.Fatalf("status = %d, want %d", resp.StatusCode, fiber.StatusGone)
	}
}
