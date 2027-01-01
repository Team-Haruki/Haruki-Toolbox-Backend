package bootstrap

import (
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"

	"github.com/gofiber/fiber/v3"
)

// The proxy in front lets a request in by the path as it was sent. A path under
// one of the prefixes that it passes on must not end at a handler of another
// prefix, whatever the router does with "." and "..".
func TestPathsWithDotSegmentsReachNoHandler(t *testing.T) {
	app, closeLog, err := newFiberApp(harukiConfig.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeLog()
	reached := ""
	for _, route := range []string{"/api/health", "/api/public/:server/:kind/:id", "/api/misc/*", "/ios/*", "/api/admin/users", "/internal/hook"} {
		app.All(route, func(c fiber.Ctx) error {
			reached = route
			return c.SendStatus(fiber.StatusNoContent)
		})
	}
	ask := func(method, target string) (int, string) {
		t.Helper()
		reached = ""
		req := httptest.NewRequest(method, "/", nil)
		// As it is sent: NewRequest would keep it too, but this does not depend on it.
		req.URL.Path, req.URL.RawPath = "", ""
		req.URL.Opaque = target
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, target, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(body)
	}

	unknownStatus, unknownBody := ask(fiber.MethodGet, "/no/such/path")
	if unknownStatus != fiber.StatusNotFound || reached != "" {
		t.Fatalf("a path that nothing serves: status %d, handler of %q", unknownStatus, reached)
	}
	for _, target := range []string{
		"/api/public/../health",
		"/api/public/jp/../../health",
		"/api/public/jp/suite/../../../health",
		"/api/misc/../health",
		"/api/misc/x/../../health",
		"/api/public/../admin/users",
		"/api/public/../../internal/hook",
		"/api/misc/../../internal/hook",
		"/ios/../internal/hook",
		"/ios/x/../../internal/hook",
		"/api/public/%2e%2e/health",
		"/api/public/%2E%2E/health",
		"/api/public/.%2e/health",
		"/api/public/%2e./health",
		"/api/public/%2e%2e/%2e%2e/internal/hook",
		"/ios/%2e%2e/internal/hook",
		"/api/./health",
		"/api/%2e/health",
		"/./api/health",
		"/api/health/.",
		"/api/health/..",
		"/api/health/%2e",
		"/api/admin/./users",
		"/internal/./hook",
		"/api/misc/./x",
		"/ios/x/..",
		"/api/public/../health?x=1",
	} {
		for _, method := range []string{fiber.MethodGet, fiber.MethodPost} {
			status, body := ask(method, target)
			if reached != "" {
				t.Errorf("%s %s reached the handler of %s", method, target, reached)
			}
			if status != unknownStatus || body != unknownBody {
				t.Errorf("%s %s: status %d, body %q; a path that nothing serves gets %d, %q", method, target, status, body, unknownStatus, unknownBody)
			}
		}
	}

	// Dots that are no dot segments are part of a name.
	for target, route := range map[string]string{
		"/api/health":                   "/api/health",
		"/api/health?x=../y":            "/api/health",
		"/api/public/jp/suite/1":        "/api/public/:server/:kind/:id",
		"/api/public/jp/suite/1.5":      "/api/public/:server/:kind/:id",
		"/api/misc/a.b/c..d":            "/api/misc/*",
		"/api/misc/.../x":               "/api/misc/*",
		"/api/misc/.well-known/x":       "/api/misc/*",
		"/api/misc/..x":                 "/api/misc/*",
		"/api/misc/x..":                 "/api/misc/*",
		"/ios/script/proxy-notify.js":   "/ios/*",
		"/ios/%2e%2e%2e":                "/ios/*",
		"/api/misc/%2ehidden":           "/api/misc/*",
		"/api/admin/users":              "/api/admin/users",
		"/internal/hook":                "/internal/hook",
		"/api/misc/file%20name%2Fx.png": "/api/misc/*",
	} {
		if status, _ := ask(fiber.MethodGet, target); reached != route || status != fiber.StatusNoContent {
			t.Errorf("GET %s: status %d, handler of %q, want the handler of %q", target, status, reached, route)
		}
	}
}

// The same for every path of up to three segments made of the spellings below,
// under each prefix that is passed on without a session: it ends at a handler
// of its own prefix or at none, although handlers wait at every other place.
func TestNoPathLeavesItsPrefix(t *testing.T) {
	app, closeLog, err := newFiberApp(harukiConfig.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeLog()
	reached := ""
	for _, route := range []string{"/api/health", "/api/public/:server/:kind/:id", "/api/public/*", "/api/misc/*", "/ios/*", "/api/admin/users", "/api/admin/*", "/internal/hook", "/internal/*", "/api/*", "/*"} {
		app.All(route, func(c fiber.Ctx) error {
			reached = route
			return c.SendStatus(fiber.StatusNoContent)
		})
	}
	own := map[string][]string{
		"/api/public/": {"/api/public/:server/:kind/:id", "/api/public/*"},
		"/api/misc/":   {"/api/misc/*"},
		"/ios/":        {"/ios/*"},
	}
	segments := []string{
		"..", ".", "%2e%2e", "%2E.", ".%2e", "%2e", "...", "..;", "%2e%2e%3b", "%252e%252e", "%c0%ae%c0%ae",
		"%2f", "%5c", "%2e%2e%2f", "..%2f..", "\\..", "..\\", "..%00", ".%00.", "%20..", "..%20", "%09..",
		"", "x", "api", "admin", "users", "health", "internal", "hook", "%69nternal", "INTERNAL",
	}
	sent, served, left := 0, 0, 0
	var try func(prefix, target string, depth int)
	try = func(prefix, target string, depth int) {
		if depth > 0 {
			sent++
			reached = ""
			req := httptest.NewRequest(fiber.MethodPost, "/", nil)
			req.URL.Path, req.URL.RawPath, req.URL.Opaque = "", "", target
			// A target that the parser of requests refuses reaches no handler either.
			if resp, err := app.Test(req); err == nil {
				resp.Body.Close()
			}
			if reached != "" {
				served++
				if !slices.Contains(own[prefix], reached) {
					if left++; left <= 20 {
						t.Errorf("%q reached the handler of %s", target, reached)
					}
				}
			}
		}
		if depth == 3 {
			return
		}
		for _, segment := range segments {
			try(prefix, strings.TrimSuffix(target, "/")+"/"+segment, depth+1)
		}
	}
	for prefix := range own {
		try(prefix, prefix, 0)
	}
	if left > 0 || served == 0 {
		t.Errorf("%d paths sent, %d served, %d of them by a handler of another prefix", sent, served, left)
	}
}

func TestIsDotSegment(t *testing.T) {
	for segment, want := range map[string]bool{
		".": true, "..": true, "%2e": true, "%2E": true, "%2e%2e": true, "%2E%2e": true, ".%2e": true, "%2e.": true,
		"": false, "...": false, "%2e%2e%2e": false, ".a": false, "a.": false, "..a": false, "a": false,
		"%2": false, "%2f": false, "%252e": false, "%2e%2": false, ".%": false, "%2e%2f": false, ". ": false,
	} {
		if got := isDotSegment([]byte(segment)); got != want {
			t.Errorf("isDotSegment(%q) = %v, want %v", segment, got, want)
		}
	}
}
