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
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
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

func TestResolveManagedUserBanFinalizeOutcome(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name               string
		sessionClearFailed bool
		oauthRevokeFailed  bool
		wantMessage        string
		wantSuccess        bool
	}{
		{
			name:        "all cleanup succeeded",
			wantMessage: "user banned",
			wantSuccess: true,
		},
		{
			name:               "session clear failed",
			sessionClearFailed: true,
			wantMessage:        "user banned, but failed to clear user sessions",
			wantSuccess:        true,
		},
		{
			name:              "oauth revoke failed",
			oauthRevokeFailed: true,
			wantMessage:       "user banned, but failed to revoke oauth tokens",
			wantSuccess:       true,
		},
		{
			name:               "all cleanup failed",
			sessionClearFailed: true,
			oauthRevokeFailed:  true,
			wantMessage:        "user banned, but failed to clear user sessions and revoke oauth tokens",
			wantSuccess:        false,
		},
	}

	for _, tc := range tests {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotMessage, gotSuccess := resolveManagedUserBanFinalizeOutcome(tc.sessionClearFailed, tc.oauthRevokeFailed)
			if gotMessage != tc.wantMessage {
				t.Fatalf("message = %q, want %q", gotMessage, tc.wantMessage)
			}
			if gotSuccess != tc.wantSuccess {
				t.Fatalf("success = %v, want %v", gotSuccess, tc.wantSuccess)
			}
		})
	}
}

// ★ A stored change also takes away the access that it ends, even when the time of
// the request runs out in between.
func TestStoredChangesEndAccessAfterTheRequestDeadline(t *testing.T) {
	endRequest := func() {}
	var ended atomic.Int32
	ory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			endRequest()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(100 * time.Millisecond):
				ended.Add(1)
			}
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(ory.Close)
	helper, _, _ := newAdminUserIntegrationSessionHelper(t)
	helper.DBManager.DB = newAdminUserTicketNotificationTestHelper(t).DBManager.DB
	helper.SessionHandler.ConfigureIdentityProvider("kratos", ory.URL, ory.URL, "", "", true, true, 5*time.Second, nil)
	helper.DBManager.DB.User.Create().SetID("target").SetName("Target").SetEmail("target@example.test").SetKratosIdentityID("kid").ExecX(t.Context())

	send := func(t *testing.T, handler fiber.Handler) string {
		t.Helper()
		app := fiber.New()
		app.Post("/:target_user_id", func(c fiber.Ctx) error {
			c.Locals("userID", "actor")
			c.Locals("userRole", roleAdmin)
			ctx, cancel := context.WithCancel(c.Context())
			defer cancel()
			endRequest = cancel
			c.SetContext(ctx)
			return handler(c)
		})
		resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/target", nil), fiber.TestConfig{Timeout: 20 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"clearedSessions":true`) {
			t.Fatalf("status %d: %s", resp.StatusCode, body)
		}
		return string(body)
	}

	t.Run("password", func(t *testing.T) {
		send(t, handleResetUserPassword(helper))
		if got := ended.Swap(0); got != 1 {
			t.Fatalf("%d requests ended the access, want 1", got)
		}
	})
	t.Run("ban", func(t *testing.T) {
		helper.DBManager.DB.User.Use(func(next postgresql.Mutator) postgresql.Mutator {
			return postgresql.MutateFunc(func(ctx context.Context, m postgresql.Mutation) (postgresql.Value, error) {
				defer endRequest()
				return next.Mutate(ctx, m)
			})
		})
		hydra := oauth2.NewHydraConfig(oauth2.HydraConfigOptions{Provider: oauth2.ProviderHydra, AdminURL: ory.URL, RequestTimeout: 5 * time.Second})
		body := send(t, handleBanUser(helper, hydra))
		if !helper.DBManager.DB.User.GetX(t.Context(), "target").Banned || !strings.Contains(body, `"revokedOAuthTokens":true`) {
			t.Fatal(body)
		}
		// One request to Kratos, and one to Hydra for each subject of the user.
		if got := ended.Swap(0); got != 3 {
			t.Fatalf("%d requests ended the access, want 3", got)
		}
	})
}
