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

// Kratos alone keeps browser sessions, so whether a user was signed out depends
// on Kratos and never on Redis, which this helper does not have.
func TestSigningAUserOutDependsOnKratosOnly(t *testing.T) {
	const identityID = "identity-target"
	for _, tc := range []struct {
		name, path, body string
		revokeStatus     int
		want             string
	}{
		{"force logout", "/target/force-logout", `{}`, http.StatusNoContent, `"clearedSessions":true`},
		{"force logout, provider down", "/target/force-logout", `{}`, http.StatusServiceUnavailable, `"clearedSessions":false`},
		{"password reset", "/target/reset-password", `{}`, http.StatusNoContent, `"clearedSessions":true`},
		{"password reset, provider down", "/target/reset-password", `{}`, http.StatusServiceUnavailable, `"clearedSessions":false`},
		{"batch", "/batch-force-logout", `{"userIds":["target"]}`, http.StatusNoContent, `"success":1`},
		{"batch, provider down", "/batch-force-logout", `{"userIds":["target"]}`, http.StatusServiceUnavailable, `"success":0`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var revocations atomic.Int32
			kratos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodDelete && r.URL.Path == "/admin/identities/"+identityID+"/sessions" {
					revocations.Add(1)
					w.WriteHeader(tc.revokeStatus)
				}
			}))
			defer kratos.Close()
			helper := newAdminUserTicketNotificationTestHelper(t)
			helper.SessionHandler = harukiAPIHelper.NewSessionHandler(nil, "")
			helper.SessionHandler.KratosPublicURL = kratos.URL
			helper.SessionHandler.KratosAdminURL = kratos.URL
			app := newAdminUserRoutesTestApp(t, helper, func(c fiber.Ctx) error { return c.Next() })
			helper.DBManager.DB.User.UpdateOneID("target").SetKratosIdentityID(identityID).ExecX(t.Context())

			req := httptest.NewRequest(http.MethodPost, "/users-test/users"+tc.path, strings.NewReader(tc.body))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			resp, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), tc.want) || revocations.Load() != 1 {
				t.Fatalf("status %d after %d revocations: %s, want %s", resp.StatusCode, revocations.Load(), body, tc.want)
			}
		})
	}
	if clearManagedUserSessions(t.Context(), &harukiAPIHelper.HarukiToolboxRouterHelpers{}, nil) {
		t.Fatal("an account without a Kratos identity reported sessions that were not cleared")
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
	var ended, cutOff atomic.Int32
	ory := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			endRequest()
			select {
			case <-r.Context().Done():
				cutOff.Add(1)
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
	seedAdminUserTicketNotificationTestUser(t, helper, "actor", "Actor", "actor@example.test", roleSuperAdmin, false, false)
	helper.DBManager.DB.User.Create().SetID("target").SetName("Target").SetEmail("target@example.test").SetKratosIdentityID("kid").ExecX(t.Context())
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "actor")
		ctx, cancel := context.WithCancel(c.Context())
		defer cancel()
		endRequest = cancel
		c.SetContext(ctx)
		return c.Next()
	})
	hydra := oauth2.NewHydraConfig(oauth2.HydraConfigOptions{Provider: oauth2.ProviderHydra, AdminURL: ory.URL, RequestTimeout: 5 * time.Second})
	RegisterAdminUserRoutes(helper, app, hydra, harukiAPIHelper.UserDataBuilder{}, func(c fiber.Ctx) error { return c.Next() }, t.TempDir())

	send := func(t *testing.T, method, path string) {
		t.Helper()
		resp, err := app.Test(httptest.NewRequest(method, "/users/target"+path, nil), fiber.TestConfig{Timeout: 20 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"clearedSessions":true`) || strings.Contains(string(body), "but failed to") {
			t.Fatalf("status %d: %s", resp.StatusCode, body)
		}
		if ended.Swap(0) == 0 || cutOff.Load() != 0 {
			t.Fatalf("%d requests that end the access were cut off, or there was none", cutOff.Load())
		}
	}

	t.Run("password", func(t *testing.T) { send(t, http.MethodPost, "/reset-password") })
	t.Run("ban", func(t *testing.T) {
		helper.DBManager.DB.User.Use(func(next postgresql.Mutator) postgresql.Mutator {
			return postgresql.MutateFunc(func(ctx context.Context, m postgresql.Mutation) (postgresql.Value, error) {
				defer endRequest()
				return next.Mutate(ctx, m)
			})
		})
		send(t, http.MethodPut, "/ban")
		if !helper.DBManager.DB.User.GetX(t.Context(), "target").Banned {
			t.Fatal("the user is not banned")
		}
	})
}
