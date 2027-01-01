package admin

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"

	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

// reauthTestApp serves the password check of two administrators in front of a
// Kratos that knows one password. asked counts the passwords it was asked about.
func reauthTestApp(t *testing.T) (app *fiber.App, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, asked *atomic.Int32, down *atomic.Bool) {
	t.Helper()
	asked, down = &atomic.Int32{}, &atomic.Bool{}
	kratos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case down.Load():
			w.WriteHeader(http.StatusBadGateway)
		case strings.HasPrefix(r.URL.Path, "/admin/identities/"):
			_, _ = io.WriteString(w, `{"id":"`+strings.TrimPrefix(r.URL.Path, "/admin/identities/")+`","traits":{"email":"admin@example.test"}}`)
		case r.URL.Path == "/self-service/login/api":
			_, _ = io.WriteString(w, `{"id":"flow"}`)
		case r.URL.Path == "/self-service/login":
			asked.Add(1)
			if body, _ := io.ReadAll(r.Body); !strings.Contains(string(body), "right-password") {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = io.WriteString(w, `{"error":{"reason":"The password is invalid"}}`)
				return
			}
			_, _ = io.WriteString(w, `{"session_token":"token","session":{"id":"temporary","active":true}}`)
		case r.URL.Path == "/sessions/whoami":
			_, _ = io.WriteString(w, `{"id":"session","active":true,"identity":{"id":"identity-a","traits":{"email":"admin@example.test"}}}`)
		case strings.HasPrefix(r.URL.Path, "/admin/sessions/"):
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(kratos.Close)
	helper, _ = newAdminSessionTestHelper(t)
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	for _, id := range []string{"a", "b"} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").SetKratosIdentityID("identity-" + id).ExecX(t.Context())
	}
	helper.DBManager.DB = db
	helper.SessionHandler.ConfigureIdentityProvider("kratos", kratos.URL, kratos.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)
	app = fiber.New()
	app.Post("/", func(c fiber.Ctx) error {
		c.Locals("userID", c.Get("X-Test-User"))
		c.Locals("userRole", roleSuperAdmin)
		return c.Next()
	}, handleAdminReauth(helper))
	return app, helper, asked, down
}

func reauthWith(t *testing.T, app *fiber.App, user, password string) (*http.Response, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"password":"`+password+`"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Test-User", user)
	req.Header.Set("X-Session-Token", "current")
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp, string(body)
}

// ★ Ten wrong passwords in a quarter of an hour, then the right one does not
// help either and Kratos is not asked. Requests at the same moment share the
// limit, another administrator has their own.
func TestAdminReauthLimitsWrongPasswords(t *testing.T) {
	app, helper, asked, _ := reauthTestApp(t)
	var wrong, limited atomic.Int32
	var wg sync.WaitGroup
	for range 3 * adminReauthAttemptLimit {
		wg.Go(func() {
			switch resp, body := reauthWith(t, app, "a", "wrong"); {
			case resp.StatusCode == fiber.StatusForbidden && strings.Contains(body, "password mismatch"):
				wrong.Add(1)
			case resp.StatusCode == fiber.StatusTooManyRequests:
				limited.Add(1)
			default:
				t.Errorf("wrong password = %d %s", resp.StatusCode, body)
			}
		})
	}
	wg.Wait()
	if wrong.Load() != adminReauthAttemptLimit || limited.Load() != 2*adminReauthAttemptLimit || asked.Load() != adminReauthAttemptLimit {
		t.Fatalf("%d wrong, %d limited, Kratos asked %d times", wrong.Load(), limited.Load(), asked.Load())
	}
	resp, body := reauthWith(t, app, "a", "right-password")
	if resp.StatusCode != fiber.StatusTooManyRequests || !strings.Contains(body, "too many password attempts, please try again later") {
		t.Fatalf("right password over the limit = %d %s", resp.StatusCode, body)
	}
	if wait, err := strconv.Atoi(resp.Header.Get("Retry-After")); err != nil || wait < 1 || wait > int(adminReauthAttemptWindow.Seconds()) {
		t.Fatalf("Retry-After = %q", resp.Header.Get("Retry-After"))
	}
	if resp, body := reauthWith(t, app, "b", "right-password"); resp.StatusCode != fiber.StatusOK {
		t.Fatalf("another administrator = %d %s", resp.StatusCode, body)
	}
	key := helper.DBManager.Redis.KeyBuilder().BuildAdminReauthAttemptKey("a")
	if err := helper.DBManager.Redis.Redis.Del(t.Context(), key).Err(); err != nil { // the window ends
		t.Fatal(err)
	}
	if resp, body := reauthWith(t, app, "a", "right-password"); resp.StatusCode != fiber.StatusOK {
		t.Fatalf("after the window = %d %s", resp.StatusCode, body)
	}
}

// Only wrong passwords count: neither the right one nor a Kratos that does not
// answer uses up an attempt, and the right one does not forgive the wrong ones.
func TestAdminReauthCountsOnlyWrongPasswords(t *testing.T) {
	app, helper, _, down := reauthTestApp(t)
	count := func(want string) {
		t.Helper()
		got, _, err := helper.DBManager.Redis.GetRawCache(t.Context(), helper.DBManager.Redis.KeyBuilder().BuildAdminReauthAttemptKey("a"))
		if err != nil || got != want {
			t.Fatalf("counted %q, want %q, %v", got, want, err)
		}
	}
	_, _ = reauthWith(t, app, "a", "wrong")
	_, _ = reauthWith(t, app, "a", "wrong")
	count("2")
	for range adminReauthAttemptLimit + 1 {
		if resp, body := reauthWith(t, app, "a", "right-password"); resp.StatusCode != fiber.StatusOK {
			t.Fatalf("right password = %d %s", resp.StatusCode, body)
		}
	}
	count("2")
	down.Store(true)
	for range adminReauthAttemptLimit + 1 {
		if resp, body := reauthWith(t, app, "a", "right-password"); resp.StatusCode != fiber.StatusInternalServerError {
			t.Fatalf("without Kratos = %d %s", resp.StatusCode, body)
		}
	}
	count("2")
}

// Without Redis nobody counts, so no password is checked.
func TestAdminReauthNeedsTheCounter(t *testing.T) {
	app, helper, asked, _ := reauthTestApp(t)
	_ = helper.DBManager.Redis.Redis.Close()
	if resp, body := reauthWith(t, app, "a", "right-password"); resp.StatusCode != fiber.StatusInternalServerError || asked.Load() != 0 {
		t.Fatalf("without Redis = %d %s, Kratos asked %d times", resp.StatusCode, body, asked.Load())
	}
}
