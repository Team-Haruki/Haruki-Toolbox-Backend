package userpasswordreset

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/gofiber/fiber/v3"
)

func TestOnlyTheOldPasswordRouteIsGone(t *testing.T) {
	app := fiber.New()
	RegisterUserResetPasswordRoutes(&harukiAPIHelper.HarukiToolboxRouterHelpers{Router: app}, nil)
	for path, want := range map[string]int{"/api/user/reset-password": fiber.StatusGone, "/api/user/reset-password/send": fiber.StatusBadRequest} {
		resp, err := app.Test(httptest.NewRequest(http.MethodPost, path, nil))
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != want {
			t.Errorf("%s = %d, want %d", path, resp.StatusCode, want)
		}
	}
}

func hookConfig(t *testing.T, token string) HookConfig {
	t.Helper()
	sum := sha256.Sum256([]byte(token))
	config, err := ParseHookConfig(strings.ToUpper(hex.EncodeToString(sum[:])))
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func TestParseHookConfig(t *testing.T) {
	if config, err := ParseHookConfig("  "); err != nil || config.Enabled() {
		t.Fatalf("empty: %v %v", config, err)
	}
	if !hookConfig(t, "token").Enabled() {
		t.Fatal("a valid hash is not enabled")
	}
	for _, value := range []string{"secret-token", strings.Repeat("a", 63), strings.Repeat("z", 64), strings.Repeat("ab", 33)} {
		if config, err := ParseHookConfig(value); err == nil || config.Enabled() || strings.Contains(err.Error(), value) {
			t.Errorf("%q: %v %v", value, config, err)
		}
	}
}

func TestHookRouteNeedsAToken(t *testing.T) {
	app := fiber.New()
	RegisterRecoveryHookRoutes(&harukiAPIHelper.HarukiToolboxRouterHelpers{Router: app}, HookConfig{})
	for _, path := range []string{RecoveryHookPath, "/internal/kratos/settings/profile"} {
		resp, err := app.Test(httptest.NewRequest(http.MethodPost, path, nil))
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != fiber.StatusNotFound {
			t.Fatalf("%s = %d, want 404 without a token", path, resp.StatusCode)
		}
	}
}
