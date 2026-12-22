package userauth

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"

	"github.com/gofiber/fiber/v3"
)

// ★ A login that runs out of time after Kratos has opened a session ends that
// session, since nobody receives its token, and gives back its rate limit place.
func TestLoginEndsItsSessionAfterTheRequestDeadline(t *testing.T) {
	var endRequest context.CancelFunc
	var ended atomic.Int32
	kratos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /self-service/login/api":
			_, _ = io.WriteString(w, `{"id":"flow"}`)
		case "POST /self-service/login":
			_, _ = io.WriteString(w, `{"session_token":"issued","session":{"id":"sid"}}`)
		case "GET /sessions/whoami":
			endRequest()
			_, _ = io.WriteString(w, `{"id":"sid","active":true,"identity":{"id":"kid","traits":{"email":"u@example.com"}}}`)
		case "DELETE /admin/sessions/sid":
			ended.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(kratos.Close)
	helper, redis := newRegisterOTPHelper(t)
	db := enttest.Open(t, "sqlite3", fmt.Sprintf("file:%s?mode=memory&cache=shared&_fk=1", t.Name()))
	t.Cleanup(func() { _ = db.Close() })
	helper.DBManager.DB = db
	db.User.Create().SetID("u").SetName("u").SetEmail("u@example.com").SetKratosIdentityID("kid").ExecX(t.Context())
	helper.SessionHandler = harukiAPIHelper.NewSessionHandler(nil, "")
	helper.SessionHandler.ConfigureIdentityProvider("kratos", kratos.URL, kratos.URL, "", "", true, true, 5*time.Second, db)

	login := handleLogin(helper, harukiCloudflare.NewClient(harukiCloudflare.Config{Bypass: true}), harukiAPIHelper.UserDataBuilder{})
	app := fiber.New()
	app.Post("/login", func(c fiber.Ctx) error {
		ctx, cancel := context.WithCancel(c.Context())
		defer cancel()
		endRequest = cancel
		c.SetContext(ctx)
		return login(c)
	})
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(`{"email":"u@example.com","password":"long-enough-password","challengeToken":"bypass"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != fiber.StatusInternalServerError || ended.Load() != 1 {
		t.Fatalf("status %d, %d sessions ended: %s", resp.StatusCode, ended.Load(), body)
	}
	if left, err := redis.Redis.Keys(t.Context(), "*").Result(); err != nil || len(left) != 0 {
		t.Fatalf("rate limit places left: %v (%v)", left, err)
	}
}
