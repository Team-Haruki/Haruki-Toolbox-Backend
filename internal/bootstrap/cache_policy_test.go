package bootstrap

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"

	"github.com/gofiber/fiber/v3"
)

// Every registered GET route is private unless it is listed here, so a new
// route cannot become cacheable by accident.
func TestRoutesArePrivateUnlessListedAsPublic(t *testing.T) {
	public := map[string]bool{
		"/public/:server/:data_type/:user_id":     true,
		"/api/public/:server/:data_type/:user_id": true,
		"/api/misc/friend_groups":                 true,
		"/api/misc/friend_links":                  true,
		"/api/misc/sponsors":                      true,
		"/api/sponsor/afdian":                     true,
		"/api/health":                             true,
		"/api/haruki-bot-neo/status":              true,
		"/ios/script/proxy-notify.js":             true,
		"/api/ios/script/proxy-notify.js":         true,
	}
	manifest, err := os.ReadFile("../../api/testdata/routes.golden")
	if err != nil {
		t.Fatal(err)
	}
	app, closeLog, err := newFiberApp(harukiConfig.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeLog()
	app.Use(func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) })

	checked := 0
	for line := range strings.Lines(string(manifest)) {
		route, isGet := strings.CutPrefix(strings.TrimSpace(line), "GET ")
		if !isGet {
			continue
		}
		checked++
		resp, err := app.Test(httptest.NewRequest("GET", strings.NewReplacer(":", "", "*", "x").Replace(route), nil))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		want := "private, no-store"
		if public[route] {
			want = ""
		}
		if strings.Contains(route, "/public/") {
			want = "no-cache"
		}
		if got := resp.Header.Get("Cache-Control"); got != want {
			t.Errorf("%s: Cache-Control = %q, want %q", route, got, want)
		}
	}
	if checked < 50 {
		t.Fatalf("only %d GET routes were checked", checked)
	}
}

func TestCachePolicyOfHandlersAndErrors(t *testing.T) {
	app, closeLog, err := newFiberApp(harukiConfig.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeLog()
	app.Get("/api/story/translations", func(c fiber.Ctx) error {
		c.Set("Cache-Control", "public, max-age=60")
		return c.SendStatus(fiber.StatusOK)
	})
	app.Get("/api/user/me", func(fiber.Ctx) error { return fiber.NewError(fiber.StatusBadGateway) })
	app.Get("/public/jp/suite/:status", func(c fiber.Ctx) error {
		status := fiber.Params[int](c, "status")
		if status >= 400 {
			return fiber.NewError(status)
		}
		return c.SendStatus(status)
	})

	for path, want := range map[string]string{
		"/api/story/translations": "public, max-age=60",
		"/api/user/me":            "private, no-store",
		"/api/no-such-route":      "private, no-store",
		"/public/jp/suite/200":    "no-cache",
		"/public/jp/suite/304":    "no-cache",
		"/public/jp/suite/403":    "no-cache",
		"/public/jp/suite/404":    "no-cache",
		"/public/jp/suite/500":    "no-cache",
		"/public/no-such-route":   "no-cache",
	} {
		resp, err := app.Test(httptest.NewRequest("GET", path, nil))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got := resp.Header.Get("Cache-Control"); got != want {
			t.Errorf("%s: Cache-Control = %q, want %q", path, got, want)
		}
	}
}
