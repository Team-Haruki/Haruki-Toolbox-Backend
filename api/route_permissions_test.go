package api

import (
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"

	storyModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/story"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	recoverer "github.com/gofiber/fiber/v3/middleware/recover"
	_ "github.com/mattn/go-sqlite3"
	goredis "github.com/redis/go-redis/v9"
)

// Every operation of the administrator API that changes something is in one of
// these two lists. What takes an account, its game data or a credential over,
// or cannot be undone, needs the password of the administrator within the last
// minutes (RequireRecentAdminReauth), so that a session alone is not enough.
var adminRoutesWithReauth = []string{
	"POST /api/admin/config/game-data-cache/purge",
	"PUT /api/admin/config/public-api-keys",
	"PUT /api/admin/config/runtime",
	"DELETE /api/admin/game-account-bindings/:server/:game_user_id",
	"PUT /api/admin/game-account-bindings/:server/:game_user_id/reassign",
	"POST /api/admin/game-account-bindings/batch-delete",
	"POST /api/admin/game-account-bindings/batch-reassign",
	"POST /api/admin/oauth-clients",
	"DELETE /api/admin/oauth-clients/:client_id",
	"PUT /api/admin/oauth-clients/:client_id",
	"PUT /api/admin/oauth-clients/:client_id/active",
	"POST /api/admin/oauth-clients/:client_id/restore",
	"POST /api/admin/oauth-clients/:client_id/rotate-secret",
	"DELETE /api/admin/oauth-clients/:client_id/webhooks/:webhook_id",
	"DELETE /api/admin/users/:target_user_id",
	"DELETE /api/admin/users/:target_user_id/authorized-social-platforms/:platform_id",
	"PUT /api/admin/users/:target_user_id/authorized-social-platforms/:platform_id",
	"PUT /api/admin/users/:target_user_id/email",
	"DELETE /api/admin/users/:target_user_id/game-account-bindings/:server/:game_user_id",
	"PUT /api/admin/users/:target_user_id/game-account-bindings/:server/:game_user_id",
	"POST /api/admin/users/:target_user_id/ios-upload-code/regenerate",
	"DELETE /api/admin/users/:target_user_id/permanent",
	"POST /api/admin/users/:target_user_id/reset-password",
	"POST /api/admin/users/:target_user_id/revoke-oauth",
	"PUT /api/admin/users/:target_user_id/role",
	"DELETE /api/admin/users/:target_user_id/social-platform",
	"PUT /api/admin/users/:target_user_id/social-platform",
	"POST /api/admin/users/batch-role",
	"POST /api/admin/webhooks",
	"DELETE /api/admin/webhooks/:webhook_id",
	"PUT /api/admin/webhooks/:webhook_id",
	"PUT /api/admin/webhooks/settings",
}

// These need no password.
var adminRoutesWithoutReauth = []string{
	// To work quickly in an incident: this is a decision, not an oversight.
	"POST /api/admin/risk/events",
	"POST /api/admin/risk/events/:event_id/resolve",
	"PUT /api/admin/risk/rules",
	"PUT /api/admin/users/:target_user_id/ban",
	"POST /api/admin/users/:target_user_id/force-logout",
	"PUT /api/admin/users/:target_user_id/unban",
	"POST /api/admin/users/batch-ban",
	"POST /api/admin/users/batch-force-logout",
	"POST /api/admin/users/batch-unban",

	// Everything else.
	"PATCH /api/admin/bot-security/alerts/:alert_id",
	"POST /api/admin/content/friend-groups",
	"DELETE /api/admin/content/friend-groups/:group_id",
	"PUT /api/admin/content/friend-groups/:group_id",
	"POST /api/admin/content/friend-groups/:group_id/items",
	"DELETE /api/admin/content/friend-groups/:group_id/items/:item_id",
	"PUT /api/admin/content/friend-groups/:group_id/items/:item_id",
	"POST /api/admin/content/friend-links",
	"DELETE /api/admin/content/friend-links/:id",
	"PUT /api/admin/content/friend-links/:id",
	"POST /api/admin/me/reauth",
	"PUT /api/admin/me/ticket-notifications",
	"POST /api/admin/oauth-clients/:client_id/revoke",
	"POST /api/admin/oauth-clients/:client_id/webhooks",
	"PUT /api/admin/oauth-clients/:client_id/webhooks/:webhook_id",
	"POST /api/admin/sponsors",
	"PUT /api/admin/sponsors/:sponsor_id",
	"POST /api/admin/sponsors/:sponsor_id/manual-durations",
	"DELETE /api/admin/sponsors/:sponsor_id/manual-durations/:entry_id",
	"PUT /api/admin/sponsors/:sponsor_id/manual-durations/:entry_id",
	"POST /api/admin/sponsors/sync/afdian",
	"PUT /api/admin/sponsors/toolbox-users/:toolbox_user_id",
	"POST /api/admin/story/translations/:scenario_id/retranslate",
	"PUT /api/admin/tickets/:ticket_id/assign",
	"POST /api/admin/tickets/:ticket_id/messages",
	"PUT /api/admin/tickets/:ticket_id/status",
	"PUT /api/admin/users/:target_user_id/allow-cn-mysekai",
	"DELETE /api/admin/users/:target_user_id/ios-upload-code",
	"POST /api/admin/users/:target_user_id/restore",
	"PUT /api/admin/users/:target_user_id/ticket-notifications",
	"POST /api/admin/users/batch-allow-cn-mysekai",
}

func TestAdminRoutesAskForAPassword(t *testing.T) {
	const proxySecret, adminOrigin = "admin-route-secret", "https://admin.example.test"
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	db.User.Create().SetID("root").SetName("root").SetEmail("root@example.test").SetRole(userSchema.RoleSuperAdmin).
		SetKratosIdentityID("identity-root").ExecX(t.Context())
	redis := goredis.NewClient(&goredis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = redis.Close() })
	hydra := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(hydra.Close)
	sessions := harukiAPIHelper.NewSessionHandler(redis, "")
	sessions.ConfigureIdentityProvider("kratos", hydra.URL, hydra.URL, "", "", true, true, 0, nil)
	sessions.ConfigureAuthProxy(true, "", proxySecret, "", "", "", "", "")
	sessions.ConfigureAuthProxySessionHeader("X-Auth-Proxy-Session-Id")
	sessions.ConfigureTrustedBrowserOrigins(adminOrigin)
	sessions.DBClient = db
	app := fiber.New()
	app.Use(recoverer.New()) // a handler that is reached misses most of its dependencies
	RegisterRoutes(&harukiAPIHelper.HarukiToolboxRouterHelpers{
		Router:         app,
		DBManager:      &database.HarukiToolboxDBManager{DB: db, Redis: &harukiRedis.HarukiRedisManager{Redis: redis}},
		SessionHandler: sessions,
		RuntimeConfig:  runtimeconfig.New(runtimeconfig.Snapshot{}, nil),
	}, Dependencies{
		HydraConfig:      harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{Provider: harukiOAuth2.ProviderHydra, AdminURL: hydra.URL}),
		AdminFrontendURL: adminOrigin,
		Story:            &storyModule.Service{},
	})

	want := map[string]bool{}
	for asks, routes := range map[bool][]string{true: adminRoutesWithReauth, false: adminRoutesWithoutReauth} {
		for _, route := range routes {
			if _, twice := want[route]; twice {
				t.Errorf("%s is listed twice", route)
			}
			want[route] = asks
		}
	}
	param := regexp.MustCompile(`:[a-z_]+`)
	for _, route := range app.GetRoutes(true) {
		if !strings.HasPrefix(route.Path, "/api/admin/") || slices.Contains([]string{http.MethodGet, http.MethodHead, http.MethodOptions}, route.Method) {
			continue
		}
		req := httptest.NewRequest(route.Method, param.ReplaceAllString(route.Path, "1"), strings.NewReader(`{}`))
		for key, value := range map[string]string{
			"Content-Type": "application/json", "Origin": adminOrigin,
			"X-Auth-Proxy-Secret": proxySecret, "X-Kratos-Identity-Id": "identity-root",
			"X-Auth-Proxy-Session-Id": "session", "X-Auth-Proxy-Session-Aal": "aal2",
		} {
			req.Header.Set(key, value)
		}
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("%s %s: %v", route.Method, route.Path, err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		name := route.Method + " " + route.Path
		asks := resp.StatusCode == http.StatusForbidden && strings.Contains(string(body), "reauthentication required")
		// A refusal for any other reason would say nothing about this route.
		if !asks && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) &&
			!strings.Contains(string(body), "story translation is disabled") {
			t.Errorf("%s answers %d %s", name, resp.StatusCode, body)
		}
		switch decided, listed := want[name]; {
		case !listed:
			t.Errorf("%s is in neither list (asks for the password: %v)", name, asks)
		case decided != asks:
			t.Errorf("%s asks for the password: %v, want %v", name, asks, decided)
		}
		delete(want, name)
	}
	for _, name := range slices.Sorted(maps.Keys(want)) {
		t.Errorf("%s is listed, but there is no such route", name)
	}
}
