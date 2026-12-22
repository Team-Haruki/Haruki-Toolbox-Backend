package bootstrap

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"

	"github.com/gofiber/fiber/v3"
)

// Without its list of pages the session guard refuses every write a browser
// makes, so the site could not save anything.
func TestSessionHandlerTrustsTheConfiguredPages(t *testing.T) {
	cfg := harukiConfig.Config{}
	cfg.UserSystem.FrontendURL = "https://toolbox.example.test/home"
	cfg.UserSystem.TrustedBrowserOrigins = []string{"https://dev.example.test"}
	cfg.OAuth2.DeviceFlow.AllowedOrigins = []string{"https://device.example.test"}

	// Kratos is not configured, so a request that gets past the check of its
	// origin ends with 503.
	check := func(origin string, want int) {
		t.Helper()
		app := fiber.New()
		app.Post("/api/user/me", newSessionHandler(cfg, nil, nil).VerifySessionToken)
		req := httptest.NewRequest(http.MethodPost, "/api/user/me", nil)
		req.Header.Set("Cookie", "ory_kratos_session=x")
		req.Header.Set("Origin", origin)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want || (want == http.StatusForbidden) != strings.Contains(string(body), "untrusted request origin") {
			t.Errorf("%s: %d %s, want %d", origin, resp.StatusCode, body, want)
		}
	}
	check("https://toolbox.example.test", http.StatusServiceUnavailable)
	check("https://dev.example.test", http.StatusServiceUnavailable)
	check("https://assets.example.test", http.StatusForbidden)
	// The origins of the device flow count while it is switched on.
	check("https://device.example.test", http.StatusForbidden)
	cfg.OAuth2.DeviceFlow.Enabled = true
	check("https://device.example.test", http.StatusServiceUnavailable)
	check("https://toolbox.example.test", http.StatusServiceUnavailable)
}
