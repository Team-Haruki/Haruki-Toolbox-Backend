package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	ticketTriageModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/tickettriage"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	_ "github.com/mattn/go-sqlite3"
)

// A ban revokes no OAuth2 grant, and the proxy vouches for whoever is signed in
// to Kratos. So every route that takes a browser session or an OAuth2 token has
// to refuse a banned user itself, the most powerful role included.
func TestProtectedRoutesRefuseABannedUser(t *testing.T) {
	const proxySecret, adminOrigin = "banned-user-routes-secret", "https://admin.example.test"
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	db.User.Create().SetID("banned").SetName("banned").SetEmail("banned@example.test").SetRole(userSchema.RoleSuperAdmin).
		SetKratosIdentityID("identity-banned").SetBanned(true).ExecX(t.Context())
	hydra := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"active":true,"sub":"identity-banned","client_id":"client","token_use":"access_token","scope":"user:read bindings:read game-data:read game-data:write"}`)
	}))
	t.Cleanup(hydra.Close)
	sessions := harukiAPIHelper.NewSessionHandler(nil, "")
	sessions.ConfigureAuthProxy(true, "", proxySecret, "", "", "", "", "")
	sessions.ConfigureTrustedBrowserOrigins(adminOrigin)
	sessions.DBClient = db
	deviceFlowOn := true // while it is off, its browser routes refuse everybody before they look at the user
	app := fiber.New()
	app.Use(recoverer.New()) // a handler that is reached misses most of its dependencies
	RegisterRoutes(&harukiAPIHelper.HarukiToolboxRouterHelpers{
		Router:         app,
		DBManager:      &database.HarukiToolboxDBManager{DB: db},
		SessionHandler: sessions,
		RuntimeConfig:  runtimeconfig.New(runtimeconfig.Snapshot{OAuth2DeviceFlowEnabled: &deviceFlowOn}, nil),
	}, Dependencies{
		HydraConfig:      harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{Provider: harukiOAuth2.ProviderHydra, AdminURL: hydra.URL}),
		OAuth2DeviceFlow: oauth2Module.NewDeviceFlowConfig(oauth2Module.DeviceFlowConfigOptions{Enabled: true, AllowedOrigins: []string{adminOrigin}}),
		AdminFrontendURL: adminOrigin,
		TicketTriage:     &ticketTriageModule.Service{},
	})

	param := regexp.MustCompile(`:[a-z_]+`)
	sessionRoutes, tokenRoutes := map[string]bool{}, map[string]bool{}
	for _, route := range app.GetRoutes(true) {
		if route.Method == http.MethodHead {
			continue
		}
		path := param.ReplaceAllString(strings.ReplaceAll(route.Path, ":toolbox_user_id", "banned"), "1")
		send := func(headers map[string]string) (int, string) {
			t.Helper()
			req := httptest.NewRequest(route.Method, path, strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Origin", adminOrigin)
			for key, value := range headers {
				req.Header.Set(key, value)
			}
			resp, err := app.Test(req)
			if err != nil {
				t.Fatalf("%s %s: %v", route.Method, route.Path, err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(body)
		}
		// The refusal of a request without credentials tells what a route takes.
		switch _, anonymous := send(nil); {
		case strings.Contains(anonymous, "missing auth proxy identity"):
			sessionRoutes[route.Method+" "+route.Path] = true
			status, body := send(map[string]string{
				"X-Auth-Proxy-Secret":      proxySecret,
				"X-Kratos-Identity-Id":     "identity-banned",
				"X-Auth-Proxy-Session-Aal": "aal2",
			})
			if status != http.StatusForbidden || !strings.Contains(body, "banned") {
				t.Errorf("%s %s answers the session of a banned user with %d %s", route.Method, route.Path, status, body)
			}
		case strings.Contains(anonymous, "missing or invalid authorization header"), strings.Contains(anonymous, "only with an OAuth2 login"):
			tokenRoutes[route.Method+" "+route.Path] = true
			status, body := send(map[string]string{"Authorization": "Bearer token"})
			if status != http.StatusUnauthorized || !strings.Contains(body, "token subject is invalid") && !strings.Contains(body, `"invalid_token"`) {
				t.Errorf("%s %s answers the token of a banned user with %d %s", route.Method, route.Path, status, body)
			}
		}
	}
	// So that a reworded refusal does not empty this test: 179 and 7 today.
	if len(sessionRoutes) < 173 || len(tokenRoutes) < 7 {
		t.Fatalf("covered %d session and %d token routes; the refusal without credentials must have changed", len(sessionRoutes), len(tokenRoutes))
	}
	// Here a signed-in user approves an application. A grant that a banned user
	// got this way would outlast the ban.
	for _, route := range []string{
		"POST /api/oauth2/login/accept", "POST /api/oauth2/consent/accept", "POST /api/oauth2/authorize/consent",
		"POST /api/oauth2/device/lookup", "POST /api/oauth2/device/approve", "POST /api/oauth2/device/deny",
	} {
		if !sessionRoutes[route] {
			t.Errorf("%s was not recognized as a session route, so nothing checked it", route)
		}
	}

	// It is the ban that closes them: the same token works once it is lifted.
	db.User.UpdateOneID("banned").SetBanned(false).ExecX(t.Context())
	req := httptest.NewRequest(http.MethodGet, "/api/oauth2/user/profile", nil)
	req.Header.Set("Authorization", "Bearer token")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the token of the unbanned user is answered with %d", resp.StatusCode)
	}
}
