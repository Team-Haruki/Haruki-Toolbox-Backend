package adminagent

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
	goredis "github.com/redis/go-redis/v9"
)

// sessionHeader names the signed-in user of a request in these tests, where the
// session middleware would.
const sessionHeader = "X-Test-User"

// officialBot is the number of the official bot in these tests.
const officialBot = "1000000001"

// fixture is the module with real stores. Its time stands still until it is
// moved.
type fixture struct {
	*testing.T
	app    *fiber.App
	db     *postgresql.Client
	redis  *miniredis.Miniredis
	helper *harukiAPIHelper.HarukiToolboxRouterHelpers
	tokens *tokenService
	now    time.Time

	requests *requestService
	// mailed are the notices to users.
	mailed []string
}

// newFixture has the super administrators root and second, who may have tokens,
// the super administrator other, who may not, and the user alice.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	db := enttest.Open(t, "sqlite3", "file:"+strings.ReplaceAll(t.Name(), "/", "-")+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	return newFixtureWith(t, db)
}

func newFixtureWith(t *testing.T, db *postgresql.Client) *fixture {
	t.Helper()
	server := miniredis.RunT(t)
	redis := goredis.NewClient(&goredis.Options{Addr: server.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = redis.Close() })

	f := &fixture{T: t, db: db, redis: server, now: time.Now().UTC().Truncate(time.Second)}
	f.user("root", userSchema.RoleSuperAdmin)
	f.user("second", userSchema.RoleSuperAdmin)
	f.user("other", userSchema.RoleSuperAdmin)
	f.user("alice", userSchema.RoleUser)
	config, err := ParseConfig(Settings{Enabled: true, AllowedUserIDs: []string{"root", "second"}, OfficialBotQQ: []string{officialBot}})
	if err != nil {
		t.Fatal(err)
	}
	f.app = fiber.New()
	f.helper = &harukiAPIHelper.HarukiToolboxRouterHelpers{
		Router:    f.app,
		DBManager: &database.HarukiToolboxDBManager{DB: db, Redis: &harukiRedis.HarukiRedisManager{Redis: redis}},
	}
	f.tokens = newTokenService(f.helper, config)
	f.tokens.now = func() time.Time { return f.now }

	f.requests = newRequestService(f.helper)
	f.requests.now = func() time.Time { return f.now }
	f.requests.mail = func(userID, address string, email mailtemplate.Email) {
		if _, err := mailtemplate.Render(email); err != nil {
			t.Errorf("the notice cannot be sent: %v", err)
		}
		f.mailed = append(f.mailed, userID+" "+address)
	}

	asUser := func(c fiber.Ctx) error {
		user, err := db.User.Get(c.Context(), strings.Clone(c.Get(sessionHeader)))
		if err != nil {
			return c.SendStatus(fiber.StatusUnauthorized)
		}
		c.Locals("userID", user.ID)
		c.Locals("userRole", string(user.Role))
		return c.Next()
	}
	admin := f.app.Group("/admin", asUser, requireAllowed(config))
	admin.Get("/tokens", handleListTokens(f.tokens))
	admin.Post("/tokens", handleCreateToken(f.helper, f.tokens))
	admin.Delete("/tokens/:token_id", handleRevokeToken(f.helper, f.tokens))
	admin.Get("/requests", handleListRequests(f.requests))
	admin.Post("/requests/:request_id/approve", handleApproveRequest(f.helper, f.requests))
	admin.Post("/requests/:request_id/reject", handleRejectRequest(f.helper, f.requests))
	return f
}

func (f *fixture) user(id string, role userSchema.Role) {
	f.Helper()
	f.db.User.Create().SetID(id).SetName("name of " + id).SetEmail(id + "@example.test").SetRole(role).
		SetKratosIdentityID("identity-" + id).SetCreatedAt(f.now.Add(-time.Hour)).ExecX(f.Context())
}

// token gives the user a token that f.now can use.
func (f *fixture) token(userID string, chosen ...Scope) (*postgresql.AdminAgentToken, string) {
	f.Helper()
	names := make([]string, len(chosen))
	for i, scope := range chosen {
		names[i] = string(scope)
	}
	row, token, err := f.tokens.create(f.Context(), userID, "laptop", names)
	if err != nil {
		f.Fatalf("create a token: %v", err)
	}
	return row, token
}

func (f *fixture) do(req *http.Request) *http.Response {
	f.Helper()
	resp, err := f.app.Test(req, fiber.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		f.Fatalf("%s %s: %v", req.Method, req.URL.Path, err)
	}
	f.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

// admin sends a request of the admin pages and returns updatedData as well.
func (f *fixture) admin(userID, method, path, body string) (*http.Response, map[string]any) {
	f.Helper()
	req := httptest.NewRequest(method, "/admin"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(sessionHeader, userID)
	resp := f.do(req)
	content, err := io.ReadAll(resp.Body)
	if err != nil {
		f.Fatal(err)
	}
	var answer struct {
		Status      int            `json:"status"`
		UpdatedData map[string]any `json:"updatedData"`
	}
	if err := json.Unmarshal(content, &answer); err != nil {
		f.Fatalf("%s %s answers %q: %v", method, path, content, err)
	}
	if answer.Status != resp.StatusCode {
		f.Fatalf("%s %s: status %d in the body, %d in the answer", method, path, answer.Status, resp.StatusCode)
	}
	return resp, answer.UpdatedData
}

func (f *fixture) audits(action string) []*postgresql.SystemLog {
	f.Helper()
	return f.db.SystemLog.Query().Where(systemlog.ActionEQ(action)).Order(systemlog.ByID()).AllX(f.Context())
}
