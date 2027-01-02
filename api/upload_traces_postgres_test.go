package api

import (
	"database/sql"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	harukiHandler "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	_ "github.com/lib/pq"
	goredis "github.com/redis/go-redis/v9"
)

// The requests are refused, all but the fetches: what an upload leaves in
// upload_logs is not noted for its own sake, and most of these leave nothing
// there. Support has to see all the same that they came.
func TestUploadStepsAreNoted(t *testing.T) {
	const proxySecret, origin = "upload-traces-test-secret", "https://toolbox.example.test"
	db, err := sql.Open("postgres", pgtest.Schema(t, "ADMIN_AGENT_TEST_PG"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	client := postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", db)))
	if err := client.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"alice", "bob"} {
		client.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").SetKratosIdentityID("identity-" + id).ExecX(t.Context())
		client.IOSScriptCode.Create().SetUserID(id).SetUploadCode("code-of-" + id).ExecX(t.Context())
	}
	hydra := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/admin/clients/") {
			_, _ = io.WriteString(w, `{"client_id":"client","metadata":{"active":true}}`)
			return
		}
		_, _ = io.WriteString(w, `{"active":true,"sub":"identity-alice","client_id":"client","token_use":"access_token","scope":"game-data:write"}`)
	}))
	t.Cleanup(hydra.Close)
	sessions := harukiAPIHelper.NewSessionHandler(nil, "")
	sessions.ConfigureAuthProxy(true, "", proxySecret, "", "", "", "", "")
	sessions.ConfigureTrustedBrowserOrigins(origin)
	sessions.DBClient = client
	policy, err := harukiHandler.CompileClientPolicy([]string{"stable"}, map[string]string{"stable": "3.1.0"})
	if err != nil {
		t.Fatal(err)
	}
	redis := goredis.NewClient(&goredis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = redis.Close() })
	tasks := harukiBackground.NewTaskGroup(nil)
	app := fiber.New()
	RegisterRoutes(&harukiAPIHelper.HarukiToolboxRouterHelpers{
		Router:         app,
		DBManager:      &database.HarukiToolboxDBManager{DB: client, Redis: &harukiRedis.HarukiRedisManager{Redis: redis}},
		SessionHandler: sessions,
	}, Dependencies{
		HydraConfig:               harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{Provider: harukiOAuth2.ProviderHydra, AdminURL: hydra.URL}),
		HarukiProxyV3ClientPolicy: policy,
		BackgroundTasks:           tasks,
	})

	type request struct {
		name, method, path string
		headers            map[string]string
		status             int
		answer, step       string
	}
	bearer := map[string]string{"Authorization": "Bearer token"}
	oldClient := maps.Clone(bearer)
	oldClient["User-Agent"] = "HarukiProxy/v3.0.0 (platform=Android)"
	session := map[string]string{"X-Auth-Proxy-Secret": proxySecret, "X-Kratos-Identity-Id": "identity-alice", "Origin": origin}
	noted := []request{
		{"module, script mode", "GET", "/ios/module/code-of-alice/jp-haruki-toolbox-suite.sgmodule?mode=script", nil, 200, "#!name", "module_script_fetched"},
		{"script", "GET", "/api/ios/script/code-of-alice/haruki-toolbox.js", nil, 200, "notifyByDefault", "script_fetched"},
		{"script upload", "POST", "/ios/script/upload", map[string]string{"X-Upload-Code": "code-of-alice"}, 400, "invalid X-Chunk-Index", "ios_script_arrived"},
		{"HarukiProxy", "POST", "/harukiproxy/v3/jp/1/suite/upload", oldClient, 400, "client_version_unsupported", "haruki_proxy_arrived"},
		{"another program", "POST", "/api/oauth2/game-data/jp/suite/1", bearer, 403, "upload not allowed", "oauth2_arrived"},
		{"manual", "POST", "/api/manual/nowhere/1/suite/upload", session, 400, "invalid server", "manual_arrived"},
	}
	send := func(r request) (took time.Duration) {
		t.Helper()
		req := httptest.NewRequest(r.method, r.path, nil)
		if r.method == "POST" {
			req = httptest.NewRequest(r.method, r.path, strings.NewReader("not game data"))
			req.Header.Set("Content-Type", "application/octet-stream")
		}
		for name, value := range r.headers {
			req.Header.Set(name, value)
		}
		begun := time.Now()
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 20 * time.Second})
		if err != nil {
			t.Fatalf("%s: %v", r.name, err)
		}
		took = time.Since(begun)
		defer func() { _ = resp.Body.Close() }()
		if body, _ := io.ReadAll(resp.Body); resp.StatusCode != r.status || !strings.Contains(string(body), r.answer) {
			t.Fatalf("%s = %d %.300s", r.name, resp.StatusCode, body)
		}
		return took
	}
	settle := func() {
		t.Helper()
		for deadline := time.Now().Add(15 * time.Second); tasks.Active() != 0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the background work does not end")
			}
		}
	}
	steps := func() (steps []string) {
		t.Helper()
		settle()
		for _, row := range client.UploadTrace.Query().Order(postgresql.Asc("id")).AllX(t.Context()) {
			steps = append(steps, row.UserID+" "+string(row.Step))
		}
		return steps
	}

	// What names no user, and what fetches nothing.
	for _, r := range []request{
		{name: "a wrong code for the module", method: "GET", path: "/ios/module/wrong/jp-haruki-toolbox-suite.sgmodule", status: 401},
		{name: "a wrong code for the script", method: "GET", path: "/ios/script/wrong/haruki-toolbox.js", status: 401},
		{name: "a wrong code for an upload", method: "POST", path: "/ios/script/wrong/upload", status: 401},
		{name: "no such module", method: "GET", path: "/ios/module/code-of-alice/haruki.txt", status: 400},
		{name: "no such mode", method: "GET", path: "/ios/module/code-of-alice/jp-haruki-toolbox-suite.sgmodule?mode=x", status: 400},
		{name: "the script of everybody", method: "GET", path: "/ios/script/proxy-notify.js", status: 200},
		{name: "HarukiProxy without a login", method: "POST", path: "/harukiproxy/v3/jp/1/suite/upload", status: 401},
		{name: "the former HarukiProxy", method: "POST", path: "/harukiproxy/jp/1/suite/upload", status: 410},
		{name: "manual without a session", method: "POST", path: "/api/manual/jp/1/suite/upload", status: 401},
	} {
		send(r)
	}
	if got := steps(); len(got) != 0 {
		t.Fatalf("noted = %q", got)
	}

	// The database hangs for this table alone, so that the answers below are about
	// nothing else. They are the same, and come at once.
	lock, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	if _, err := lock.ExecContext(t.Context(), "LOCK TABLE upload_traces IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	for _, r := range noted {
		if took := send(r); took > time.Second {
			t.Errorf("%s took %s while the database hangs", r.name, took)
		}
	}
	if tasks.Active() == 0 {
		t.Error("nothing waits for the database, so this shows nothing")
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	settle()
	client.UploadTrace.Delete().ExecX(t.Context())

	var want []string
	for _, r := range noted {
		send(r)
		if want = append(want, "alice "+r.step); !slices.Equal(steps(), want) {
			t.Fatalf("after %s: noted %q, want %q", r.name, steps(), want)
		}
	}
	// This answer takes up to three seconds on purpose.
	send(request{name: "module, proxy mode", method: "GET", path: "/api/ios/module/code-of-bob/jp-haruki-toolbox-suite.sgmodule", status: 200})
	if want = append(want, "bob module_proxy_fetched"); !slices.Equal(steps(), want) {
		t.Fatalf("noted %q, want %q", steps(), want)
	}

	// Nothing about a request is kept but its time.
	var columns string
	if err := db.QueryRowContext(t.Context(), `SELECT string_agg(column_name, ' ' ORDER BY ordinal_position) FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'upload_traces'`).Scan(&columns); err != nil {
		t.Fatal(err)
	}
	if columns != "id step last_at user_id" {
		t.Errorf("columns = %q", columns)
	}
}
