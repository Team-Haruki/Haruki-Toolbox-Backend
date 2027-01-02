package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	ticketTriageModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/tickettriage"
	userAuthModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userauth"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"

	"github.com/gofiber/fiber/v3"
)

func TestRegisterAdminRoutesRunsSessionMiddlewareOncePerRequest(t *testing.T) {
	var whoamiCalls atomic.Int64
	kratos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sessions/whoami" {
			http.NotFound(w, r)
			return
		}
		whoamiCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"session-1","active":true,"authenticator_assurance_level":"aal2","identity":{"id":"identity-1","traits":{}}}`)
	}))
	defer kratos.Close()

	sessionHandler := harukiAPIHelper.NewSessionHandler(nil, "")
	sessionHandler.ConfigureIdentityProvider(
		"kratos",
		kratos.URL,
		"",
		"X-Session-Token",
		"ory_kratos_session",
		false,
		false,
		time.Second,
		nil,
	)
	sessionHandler.KratosIdentityResolver = func(context.Context, string, string) (string, error) {
		return "admin-user-1", nil
	}

	app := fiber.New()
	apiHelper := &harukiAPIHelper.HarukiToolboxRouterHelpers{
		Router:         app,
		SessionHandler: sessionHandler,
	}
	registerAdminRoutes(apiHelper, Dependencies{HydraConfig: harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{}), AdminFrontendURL: "https://admin.example.com"})

	for _, method := range []string{
		http.MethodGet,
		http.MethodPost,
		http.MethodPut,
		http.MethodPatch,
		http.MethodDelete,
	} {
		t.Run(method, func(t *testing.T) {
			before := whoamiCalls.Load()
			req := httptest.NewRequest(method, "/api/admin/__session_middleware_probe__", nil)
			req.Header.Set("X-Session-Token", "test-session")
			req.Header.Set("Origin", "https://admin.example.com")

			resp, err := app.Test(req)
			if err != nil {
				t.Fatalf("app.Test returned error: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != fiber.StatusNotFound {
				t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusNotFound)
			}

			if got := whoamiCalls.Load() - before; got != 1 {
				t.Fatalf("session middleware calls = %d, want 1", got)
			}
		})
	}
}

func newManifestApp(t *testing.T) *fiber.App {
	t.Helper()
	app := fiber.New()
	apiHelper := &harukiAPIHelper.HarukiToolboxRouterHelpers{
		Router:         app,
		DBManager:      &database.HarukiToolboxDBManager{},
		SessionHandler: harukiAPIHelper.NewSessionHandler(nil, ""),
	}
	RegisterRoutes(apiHelper, Dependencies{
		HydraConfig: harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{}),
		// The internal API registers only when its token hash is configured.
		OAuth2InternalAPI: testInternalAPIConfig(t),
		// So does the endpoint that Kratos asks about a recovery.
		RecoveryHook: testRecoveryHookConfig(t),
		// So is the bot security alert ingest.
		BotSecurityIngest: testBotSecurityIngestConfig(t),
		// And the internal upload.
		InternalUpload: testInternalUploadConfig(t),
		// And the binding check of Event Tracker.
		BindingCheckToken: testBindingCheckToken(t),
		// And what administrators see of the first look at new tickets.
		TicketTriage: &ticketTriageModule.Service{},
	})
	return app
}

// Every other route has the default deadline, or that of the administrator API. A
// handler that uploads, streams or keeps a connection open belongs in this list,
// and has to limit its work itself.
func TestRoutesWithADeadlineOfTheirOwn(t *testing.T) {
	name := func(handler fiber.Handler) string {
		return runtime.FuncForPC(reflect.ValueOf(handler).Pointer()).Name()
	}
	unlimited, longer := name(harukiAPIHelper.NoRequestDeadline), name(harukiAPIHelper.RequestDeadline(time.Hour))
	got := make(map[string][]string)
	for _, route := range newManifestApp(t).GetRoutes(true) {
		if route.Method == http.MethodHead {
			continue
		}
		for _, handler := range route.Handlers {
			if kind := name(handler); kind == unlimited || kind == longer {
				got[kind] = append(got[kind], route.Method+" "+route.Path)
			}
		}
	}
	want := map[string][]string{
		unlimited: {
			"GET /api/inherit/captcha/ws",
			"GET /api/inherit/jobs/:job_id/ws",
			"GET /api/ios/proxy/:server/suite/user/:user_id",
			"GET /ios/proxy/:server/suite/user/:user_id",
			"POST /api/harukiproxy/v3/:server/:user_id/:data_type/upload",
			"POST /api/ios/proxy/:server/user/:user_id/mysekai",
			"POST /api/manual/:server/:user_id/:data_type/upload",
			"POST /api/oauth2/game-data/:server/:data_type/:user_id",
			"POST /harukiproxy/v3/:server/:user_id/:data_type/upload",
			"POST /internal/upload/:server/:user_id/:data_type",
			"POST /ios/proxy/:server/user/:user_id/mysekai",
			"PUT /api/ios/proxy/:server/user/:user_id/mysekai/birthday-party/:party_id/delivery",
			"PUT /ios/proxy/:server/user/:user_id/mysekai/birthday-party/:party_id/delivery",
		},
		longer: {
			"DELETE /api/admin/oauth-clients/:client_id",
			"POST /api/admin/game-account-bindings/batch-delete",
			"POST /api/admin/game-account-bindings/batch-reassign",
			"POST /api/admin/oauth-clients/:client_id/revoke",
			"POST /api/admin/sponsors/sync/afdian",
			"POST /api/admin/users/batch-allow-cn-mysekai",
			"POST /api/admin/users/batch-ban",
			"POST /api/admin/users/batch-force-logout",
			"POST /api/admin/users/batch-role",
			"POST /api/admin/users/batch-unban",
			"PUT /api/admin/oauth-clients/:client_id/active",
		},
	}
	for kind, routes := range want {
		sort.Strings(got[kind])
		if !reflect.DeepEqual(got[kind], routes) {
			t.Errorf("%s\ngot  %q\nwant %q", kind, got[kind], routes)
		}
	}
}

func TestRouteManifest(t *testing.T) {
	actual := routeManifest(newManifestApp(t))
	goldenPath := filepath.Join("testdata", "routes.golden")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(goldenPath, []byte(actual), 0o644); err != nil {
			t.Fatalf("update route manifest: %v", err)
		}
	}
	expected, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("read route manifest: %v", err)
	}
	if actual != string(expected) {
		t.Fatalf(
			"registered route manifest changed; review the method/path diff and run UPDATE_GOLDEN=1 go test ./api -run TestRouteManifest after approving it\n\nexpected:\n%s\nactual:\n%s",
			expected,
			actual,
		)
	}
}

// The former login, registration and password routes answer 410 whatever the
// session handler is configured with: there is no local login to fall back to.
func TestFormerLoginRoutesAnswerGone(t *testing.T) {
	app := newRoutesApp(t, oauth2Module.InternalAPIConfig{})
	for _, route := range []struct{ method, path string }{
		{http.MethodPost, "/api/user/login"},
		{http.MethodPost, "/api/user/register"},
		{http.MethodPost, "/api/user/reset-password"},
		{http.MethodPut, "/api/user/u-1/change-password"},
	} {
		req := httptest.NewRequest(route.method, route.path, strings.NewReader("{}"))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("%s %s: %v", route.method, route.path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusGone || !strings.Contains(string(body), userAuthModule.ManagedIdentityMessage) {
			t.Errorf("%s %s = %d %s, want 410 with the pointer to Kratos", route.method, route.path, resp.StatusCode, body)
		}
	}
}

func routeManifest(app *fiber.App) string {
	entries := make(map[string]struct{})
	for _, route := range app.GetRoutes(true) {
		// Fiber automatically mirrors GET routes as HEAD routes. Those entries are
		// framework noise rather than an independently registered API contract.
		if route.Method == http.MethodHead {
			continue
		}
		entries[route.Method+" "+route.Path] = struct{}{}
	}

	manifest := make([]string, 0, len(entries))
	for entry := range entries {
		manifest = append(manifest, entry)
	}
	sort.Strings(manifest)
	return strings.Join(manifest, "\n") + "\n"
}
