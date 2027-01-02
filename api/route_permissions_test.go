package api

import (
	"fmt"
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
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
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
	"POST /api/admin/agent/requests/:request_id/approve",
	"POST /api/admin/agent/tokens",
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
	"POST /api/admin/oauth-clients/:client_id/webhooks",
	"DELETE /api/admin/oauth-clients/:client_id/webhooks/:webhook_id",
	"PUT /api/admin/oauth-clients/:client_id/webhooks/:webhook_id",
	"DELETE /api/admin/users/:target_user_id",
	"DELETE /api/admin/users/:target_user_id/authorized-social-platforms/:platform_id",
	"PUT /api/admin/users/:target_user_id/authorized-social-platforms/:platform_id",
	"PUT /api/admin/users/:target_user_id/email",
	"DELETE /api/admin/users/:target_user_id/game-account-bindings/:server/:game_user_id",
	"PUT /api/admin/users/:target_user_id/game-account-bindings/:server/:game_user_id",
	"POST /api/admin/users/:target_user_id/ios-upload-code/regenerate",
	"DELETE /api/admin/users/:target_user_id/permanent",
	"POST /api/admin/users/:target_user_id/reset-password",
	"POST /api/admin/users/:target_user_id/restore",
	"POST /api/admin/users/:target_user_id/revoke-oauth",
	"PUT /api/admin/users/:target_user_id/role",
	"DELETE /api/admin/users/:target_user_id/social-platform",
	"PUT /api/admin/users/:target_user_id/social-platform",
	"POST /api/admin/users/batch-role",
}

// These need no password.
var adminRoutesWithoutReauth = []string{
	// To work quickly in an incident: this is a decision, not an oversight.
	"POST /api/admin/oauth-clients/:client_id/revoke",
	"DELETE /api/admin/users/:target_user_id/ios-upload-code",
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
	"POST /api/admin/agent/requests/:request_id/reject", // changes nothing but the request
	"DELETE /api/admin/agent/tokens/:token_id",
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
	"PUT /api/admin/users/:target_user_id/ticket-notifications",
	"POST /api/admin/users/batch-allow-cn-mysekai",
}

// adminAPI is the administrator API with its real routes. A handler that is
// reached misses most of its dependencies.
type adminAPI struct {
	*testing.T
	app   *fiber.App
	db    *postgresql.Client
	redis *goredis.Client
}

func newAdminAPI(t *testing.T) *adminAPI {
	t.Helper()
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	redis := goredis.NewClient(&goredis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = redis.Close() })
	ory := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(ory.Close)
	sessions := harukiAPIHelper.NewSessionHandler(redis, "")
	sessions.ConfigureIdentityProvider("kratos", ory.URL, ory.URL, "", "", true, true, 0, nil)
	sessions.ConfigureAuthProxy(true, "", adminAPISecret, "", "", "", "", "")
	sessions.ConfigureAuthProxySessionHeader("X-Auth-Proxy-Session-Id")
	sessions.ConfigureTrustedBrowserOrigins(adminAPIOrigin)
	sessions.DBClient = db
	app := fiber.New()
	app.Use(recoverer.New())
	RegisterRoutes(&harukiAPIHelper.HarukiToolboxRouterHelpers{
		Router:         app,
		DBManager:      &database.HarukiToolboxDBManager{DB: db, Redis: &harukiRedis.HarukiRedisManager{Redis: redis}},
		SessionHandler: sessions,
		RuntimeConfig:  runtimeconfig.New(runtimeconfig.Snapshot{}, nil),
	}, Dependencies{
		HydraConfig:      harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{Provider: harukiOAuth2.ProviderHydra, AdminURL: ory.URL}),
		AdminFrontendURL: adminAPIOrigin,
		Story:            &storyModule.Service{},
		AdminAgent:       testAdminAgentConfig(t),
	})
	return &adminAPI{T: t, app: app, db: db, redis: redis}
}

const adminAPISecret, adminAPIOrigin = "admin-route-secret", "https://admin.example.test"

func (a *adminAPI) user(id string, role userSchema.Role) {
	a.Helper()
	a.db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").SetRole(role).SetKratosIdentityID("identity-" + id).ExecX(a.Context())
}

func (a *adminAPI) send(userID, method, path, body string) (int, string) {
	a.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for key, value := range map[string]string{
		"Content-Type": "application/json", "Origin": adminAPIOrigin,
		"X-Auth-Proxy-Secret": adminAPISecret, "X-Kratos-Identity-Id": "identity-" + userID,
		"X-Auth-Proxy-Session-Id": "session", "X-Auth-Proxy-Session-Aal": "aal2",
	} {
		req.Header.Set(key, value)
	}
	resp, err := a.app.Test(req)
	if err != nil {
		a.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(answer)
}

// changing are the routes that are no reads.
func (a *adminAPI) changing() (routes []fiber.Route) {
	for _, route := range a.app.GetRoutes(true) {
		if strings.HasPrefix(route.Path, "/api/admin/") && !slices.Contains([]string{http.MethodGet, http.MethodHead, http.MethodOptions}, route.Method) {
			routes = append(routes, route)
		}
	}
	return routes
}

var routeParameter = regexp.MustCompile(`:[a-z_]+`)

func TestAdminRoutesAskForAPassword(t *testing.T) {
	admin := newAdminAPI(t)
	admin.user("root", userSchema.RoleSuperAdmin)

	want := map[string]bool{}
	for asks, routes := range map[bool][]string{true: adminRoutesWithReauth, false: adminRoutesWithoutReauth} {
		for _, route := range routes {
			if _, twice := want[route]; twice {
				t.Errorf("%s is listed twice", route)
			}
			want[route] = asks
		}
	}
	for _, route := range admin.changing() {
		status, body := admin.send("root", route.Method, routeParameter.ReplaceAllString(route.Path, "1"), `{}`)
		name := route.Method + " " + route.Path
		asks := status == http.StatusForbidden && strings.Contains(body, "reauthentication required")
		// A refusal for any other reason would say nothing about this route.
		if !asks && (status == http.StatusUnauthorized || status == http.StatusForbidden) &&
			!strings.Contains(body, "story translation is disabled") {
			t.Errorf("%s answers %d %s", name, status, body)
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

// Only a super admin changes the account of an admin or what belongs to it. An
// ordinary admin may read there, and changes the accounts of users.
func TestOnlySuperAdminsChangeAdmins(t *testing.T) {
	const refusal = "only super admin can manage admin users"
	admin := newAdminAPI(t)
	ctx := t.Context()
	admin.user("actor", userSchema.RoleAdmin)
	admin.user("peer", userSchema.RoleAdmin)
	admin.user("member", userSchema.RoleUser)
	admin.redis.Set(ctx, "admin:reauth:actor:authproxy-session:session", "now", 0)
	for id, owner := range map[string]string{"100": "peer", "200": "member"} {
		admin.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID(id).SetVerified(true).SetUserID(owner).ExecX(ctx)
	}
	admin.db.SocialPlatformInfo.Create().SetPlatform("qq").SetPlatformUserID("10001").SetVerified(true).SetUserSocialPlatformInfo("peer").ExecX(ctx)
	admin.db.AuthorizeSocialPlatformInfo.Create().SetUserID("peer").SetPlatform("qq").SetPlatformUserID("10002").SetPlatformID(1).SetComment("").ExecX(ctx)
	admin.db.IOSScriptCode.Create().SetUserID("peer").SetUploadCode("code").ExecX(ctx)
	account := func() string {
		return fmt.Sprint(admin.db.User.Query().Where(userSchema.IDEQ("peer")).
			WithGameAccountBindings().WithSocialPlatformInfo().WithAuthorizedSocialPlatforms().WithIosScriptCode().OnlyX(ctx),
			admin.db.GameAccountBinding.Query().WithUser().AllX(ctx), admin.db.SocialPlatformInfo.Query().AllX(ctx),
			admin.db.AuthorizeSocialPlatformInfo.Query().AllX(ctx), admin.db.IOSScriptCode.Query().AllX(ctx))
	}
	before := account()

	// Every route with a user in its path, also one that is added later. The
	// body would do for each of them.
	routes := 0
	for _, route := range admin.changing() {
		if !strings.Contains(route.Path, ":target_user_id") && !strings.Contains(route.Path, ":toolbox_user_id") {
			continue
		}
		routes++
		path := strings.NewReplacer(":target_user_id", "peer", ":toolbox_user_id", "peer", ":server", "jp", ":game_user_id", "100", ":platform_id", "1").Replace(route.Path)
		status, body := admin.send("actor", route.Method, path, `{"confirmUserId":"peer","role":"user","email":"new@example.test","platform":"qq","userId":"1","verified":true,"allowCNMysekai":true,"enabled":true,"revokeAll":true,"access":"granted","note":"x"}`)
		if status != http.StatusForbidden || !strings.Contains(body, refusal) && !strings.Contains(body, "insufficient permissions") {
			t.Errorf("%s %s = %d %s", route.Method, route.Path, status, body)
		}
	}
	if routes < 20 {
		t.Errorf("only %d routes were tried", routes)
	}

	// The others name the user in the body, or an account of the user.
	for _, tc := range []struct{ method, path, body, want string }{
		{"POST", "/users/batch-ban", `{"userIds":["peer"]}`, `"code":"permission_denied"`},
		{"POST", "/users/batch-unban", `{"userIds":["peer"]}`, `"code":"permission_denied"`},
		{"POST", "/users/batch-force-logout", `{"userIds":["peer"]}`, `"code":"permission_denied"`},
		{"POST", "/users/batch-allow-cn-mysekai", `{"userIds":["peer"],"allowCNMysekai":true}`, `"code":"permission_denied"`},
		{"POST", "/users/batch-role", `{"userIds":["peer"],"role":"user"}`, "insufficient permissions"},
		{"DELETE", "/game-account-bindings/jp/100", ``, refusal},
		{"PUT", "/game-account-bindings/jp/100/reassign", `{"targetUserId":"member"}`, refusal},
		{"PUT", "/game-account-bindings/jp/200/reassign", `{"targetUserId":"peer"}`, refusal},
		{"POST", "/game-account-bindings/batch-delete", `{"items":[{"server":"jp","gameUserId":"100"}]}`, `"code":"permission_denied"`},
		{"POST", "/game-account-bindings/batch-reassign", `{"items":[{"server":"jp","gameUserId":"100","targetUserId":"member"}]}`, `"code":"permission_denied"`},
		{"POST", "/game-account-bindings/batch-reassign", `{"items":[{"server":"jp","gameUserId":"200","targetUserId":"peer"}]}`, refusal},
	} {
		if status, body := admin.send("actor", tc.method, "/api/admin"+tc.path, tc.body); !strings.Contains(body, tc.want) {
			t.Errorf("%s %s %s = %d %s, want %s", tc.method, tc.path, tc.body, status, body, tc.want)
		}
	}
	if after := account(); after != before {
		t.Errorf("the account changed:\n%s\n%s", before, after)
	}

	for _, path := range []string{"detail", "activity", "role", "game-account-bindings", "social-platform", "authorized-social-platforms"} {
		if status, body := admin.send("actor", "GET", "/api/admin/users/peer/"+path, ""); status != http.StatusOK {
			t.Errorf("reading %s = %d %s", path, status, body)
		}
	}
	// The upload code is a credential, so it is not among what an admin reads of
	// another one. The answer is that of somebody without a code.
	admin.user("root", userSchema.RoleSuperAdmin)
	admin.db.IOSScriptCode.Create().SetUserID("member").SetUploadCode("member-code").ExecX(ctx)
	for _, tc := range []struct {
		reader, target string
		shown          bool
	}{{"actor", "peer", false}, {"actor", "member", true}, {"root", "peer", true}} {
		status, body := admin.send(tc.reader, "GET", "/api/admin/users/"+tc.target+"/detail", "")
		if status != http.StatusOK || strings.Contains(body, "iosUploadCode") != tc.shown {
			t.Errorf("%s reads %s = %d %s, code wanted: %v", tc.reader, tc.target, status, body, tc.shown)
		}
	}
	if status, body := admin.send("actor", "PUT", "/api/admin/users/member/allow-cn-mysekai", `{"allowCNMysekai":true}`); status != http.StatusOK || !admin.db.User.GetX(ctx, "member").AllowCnMysekai {
		t.Errorf("changing a user = %d %s", status, body)
	}
}
