package adminusers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	json "encoding/json/v2"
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

// With linked logout, the administrator learns that applications may still be
// signed in, and from the next attempt that they are not any more.
func TestForceLogoutReportsLoginsThatRemain(t *testing.T) {
	helper, _, ctx := newAdminUserIntegrationSessionHelper(t)
	helper.DBManager.DB = newAdminUserTicketNotificationTestHelper(t).DBManager.DB
	db := helper.DBManager.DB
	db.User.Create().SetID("target").SetName("Target").SetEmail("target@example.test").SetKratosIdentityID("identity-target").SaveX(ctx)
	kratosStatus := http.StatusNoContent
	kratos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete || r.URL.Path != "/admin/identities/identity-target/sessions" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(kratosStatus)
	}))
	t.Cleanup(kratos.Close)
	helper.SessionHandler.ConfigureIdentityProvider("kratos", kratos.URL, kratos.URL, "", "", true, true, time.Second, nil)
	failure := errors.New("Hydra is down")
	helper.SessionHandler.SessionsRevoked = func(context.Context, string) error { return failure }

	app := fiber.New()
	app.Post("/users/:target_user_id/force-logout", func(c fiber.Ctx) error {
		c.Locals("userID", "actor")
		c.Locals("userRole", roleSuperAdmin)
		return c.Next()
	}, handleForceLogoutUser(helper))
	forceLogout := func(wantMessage string, wantCleared bool) {
		t.Helper()
		resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/users/target/force-logout", nil))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		var answer harukiAPIHelper.GenericResponse[adminForceLogoutResponse]
		if err := json.UnmarshalRead(resp.Body, &answer); err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || answer.Message != wantMessage || answer.UpdatedData == nil || answer.UpdatedData.ClearedSessions != wantCleared {
			t.Fatalf("force-logout: %d %+v, want %q", resp.StatusCode, answer, wantMessage)
		}
	}
	forceLogout("user sessions cleared partially", false)
	// Kratos has no session left to end, and says so with a 404.
	kratosStatus, failure = http.StatusNotFound, nil
	forceLogout("user sessions cleared", true)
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

// A ban closes Toolbox only: the grants of the user, which other applications
// sign in with, stay as they are and work again when the ban is lifted.
func TestBanEndsSessionsAndLeavesOAuthGrantsAlone(t *testing.T) {
	for _, tc := range []struct{ name, method, path, body, action string }{
		{"one user", http.MethodPut, "/target/ban", `{"reason":"spam"}`, adminAuditActionUserBan},
		{"batch", http.MethodPost, "/batch-ban", `{"userIds":["target"]}`, adminAuditActionUserBatchPrefix + adminBatchActionBan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helper, _, ctx := newAdminUserIntegrationSessionHelper(t)
			db := newAdminUserTicketNotificationTestHelper(t).DBManager.DB
			helper.DBManager.DB = db
			kratos := newFakeKratos(t, helper)
			helper.SessionHandler.SessionsRevoked = func(context.Context, string) error {
				t.Error("the ban reached for the logins of other applications")
				return nil
			}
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
			if ended := kratos.sessionsEnded.Load(); ended != 1 {
				t.Fatalf("the sessions of the banned user were ended %d times, want once", ended)
			}
			if row := onlySystemLog(t, helper, tc.action); row.Result != "success" {
				t.Fatalf("audit = %s %v", row.Result, row.Metadata)
			}

			// Without Kratos the ban holds, and says what is left.
			kratos.status.Store(http.StatusServiceUnavailable)
			if body := ban(); !strings.Contains(body, "user banned, but failed to clear user sessions") {
				t.Fatalf("the answer hides the sessions left over: %s", body)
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
