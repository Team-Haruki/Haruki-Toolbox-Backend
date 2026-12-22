package adminusers

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	goredis "github.com/redis/go-redis/v9"
)

func newAdminUserIntegrationSessionHelper(t *testing.T) (*harukiAPIHelper.HarukiToolboxRouterHelpers, *harukiRedis.HarukiRedisManager, context.Context) {
	t.Helper()

	srv, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run() error: %v", err)
	}
	t.Cleanup(func() {
		srv.Close()
	})

	client := goredis.NewClient(&goredis.Options{Addr: srv.Addr()})
	t.Cleanup(func() {
		_ = client.Close()
	})

	redisManager := &harukiRedis.HarukiRedisManager{Redis: client}
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{
		DBManager:      &database.HarukiToolboxDBManager{Redis: redisManager},
		SessionHandler: harukiAPIHelper.NewSessionHandler(client, "local-sign-key"),
	}
	return helper, redisManager, context.Background()
}

func TestClearManagedUserSessionsClearsLocalSessions(t *testing.T) {
	helper, redisManager, ctx := newAdminUserIntegrationSessionHelper(t)

	if err := redisManager.Redis.Set(ctx, "u1:s1", "1", time.Minute).Err(); err != nil {
		t.Fatalf("seed key u1:s1 failed: %v", err)
	}
	if err := redisManager.Redis.Set(ctx, "u1:s2", "1", time.Minute).Err(); err != nil {
		t.Fatalf("seed key u1:s2 failed: %v", err)
	}
	if err := redisManager.Redis.Set(ctx, "u2:s1", "1", time.Minute).Err(); err != nil {
		t.Fatalf("seed key u2:s1 failed: %v", err)
	}

	sessionClearFailed := clearManagedUserSessions(ctx, helper, "u1", nil)
	if sessionClearFailed {
		t.Fatalf("sessionClearFailed = true, want false")
	}

	keys, err := redisManager.Redis.Keys(ctx, "u1:*").Result()
	if err != nil {
		t.Fatalf("query keys for u1 failed: %v", err)
	}
	if len(keys) != 0 {
		t.Fatalf("expected u1 sessions to be cleared, got keys=%v", keys)
	}

	keys, err = redisManager.Redis.Keys(ctx, "u2:*").Result()
	if err != nil {
		t.Fatalf("query keys for u2 failed: %v", err)
	}
	if len(keys) != 1 {
		t.Fatalf("expected u2 sessions to remain, got keys=%v", keys)
	}
}

func TestClearManagedUserSessionsReportsFailureWhenRedisUnavailable(t *testing.T) {
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{
		SessionHandler: harukiAPIHelper.NewSessionHandler(nil, "local-sign-key"),
	}
	sessionClearFailed := clearManagedUserSessions(context.Background(), helper, "u1", nil)
	if !sessionClearFailed {
		t.Fatalf("sessionClearFailed = false, want true")
	}
}

// A ban closes Toolbox only: the grants of the user, which other applications
// sign in with, stay as they are and work again when the ban is lifted.
func TestBanEndsSessionsAndLeavesOAuthGrantsAlone(t *testing.T) {
	for _, tc := range []struct{ name, method, path, body, action string }{
		{"one user", http.MethodPut, "/target/ban", `{"reason":"spam"}`, adminAuditActionUserBan},
		{"batch", http.MethodPost, "/batch-ban", `{"userIds":["target"]}`, adminAuditActionUserBatchPrefix + adminBatchActionBan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helper, redisManager, ctx := newAdminUserIntegrationSessionHelper(t)
			db := newAdminUserTicketNotificationTestHelper(t).DBManager.DB
			helper.DBManager.DB = db
			var hydraCalls atomic.Int32
			hydra := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				hydraCalls.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}))
			t.Cleanup(hydra.Close)
			seedAdminUserTicketNotificationTestUser(t, helper, "actor", "Actor", "actor@example.test", roleSuperAdmin, false, false)
			db.User.Create().SetID("target").SetName("Target").SetEmail("target@example.test").SetKratosIdentityID("identity-target").ExecX(ctx)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error { c.Locals("userID", "actor"); return c.Next() })
			RegisterAdminUserRoutes(helper, app.Group("/admin"), oauth2.NewHydraConfig(oauth2.HydraConfigOptions{Provider: oauth2.ProviderHydra, AdminURL: hydra.URL}),
				harukiAPIHelper.UserDataBuilder{}, func(c fiber.Ctx) error { return c.Next() }, t.TempDir())

			ban := func() string {
				t.Helper()
				redisManager.Redis.Set(ctx, "target:session", "1", time.Minute)
				req := httptest.NewRequest(tc.method, "/admin/users"+tc.path, strings.NewReader(tc.body))
				req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
				resp, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
				if err != nil {
					t.Fatal(err)
				}
				defer resp.Body.Close()
				body, _ := io.ReadAll(resp.Body)
				if resp.StatusCode != fiber.StatusOK || !db.User.GetX(ctx, "target").Banned {
					t.Fatalf("status %d, not banned: %s", resp.StatusCode, body)
				}
				if hydraCalls.Load() != 0 {
					t.Fatal("the ban reached for the OAuth2 grants")
				}
				if strings.Contains(strings.ToLower(string(body)), "oauth") {
					t.Fatalf("the answer speaks of grants: %s", body)
				}
				return string(body)
			}
			if body := ban(); strings.Contains(body, "failed to") || strings.Contains(body, adminBatchResultCodeCleanupFailed) {
				t.Fatalf("a complete ban reports leftovers: %s", body)
			}
			if left := redisManager.Redis.Exists(ctx, "target:session").Val(); left != 0 {
				t.Fatal("the session of the banned user is still there")
			}
			if row := onlySystemLog(t, helper, tc.action); row.Result != "success" {
				t.Fatalf("audit = %s %v", row.Result, row.Metadata)
			}

			// Without the session store the ban holds, and says what is left.
			_ = redisManager.Redis.Close()
			if body := ban(); !strings.Contains(body, "user banned, but failed to clear user sessions") {
				t.Fatalf("the answer hides the sessions left over: %s", body)
			}
		})
	}
}
