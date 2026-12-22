package userpasswordreset

import (
	"context"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	goredis "github.com/redis/go-redis/v9"
)

func TestHandleSendResetPasswordViaKratos(t *testing.T) {
	miniRedis, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run() error: %v", err)
	}
	defer miniRedis.Close()

	redisClient := goredis.NewClient(&goredis.Options{Addr: miniRedis.Addr()})
	defer func() {
		_ = redisClient.Close()
	}()

	var gotMethod string
	var gotEmail string
	kratosServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/self-service/recovery/api":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"flow-recovery-api-1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/self-service/recovery":
			if flow := r.URL.Query().Get("flow"); flow != "flow-recovery-api-1" {
				t.Fatalf("flow = %q, want %q", flow, "flow-recovery-api-1")
			}
			var payload map[string]string
			if err := json.UnmarshalRead(r.Body, &payload); err != nil {
				t.Fatalf("decode recovery payload failed: %v", err)
			}
			gotMethod = payload["method"]
			gotEmail = payload["email"]
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"state":"sent_email"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer kratosServer.Close()

	sessionHandler := harukiAPIHelper.NewSessionHandler(redisClient, "local-sign-key")
	sessionHandler.ConfigureIdentityProvider("kratos", kratosServer.URL, "", "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)
	apiHelper := &harukiAPIHelper.HarukiToolboxRouterHelpers{
		DBManager: &database.HarukiToolboxDBManager{
			Redis: &harukiRedis.HarukiRedisManager{
				Redis: redisClient,
			},
		},
		SessionHandler: sessionHandler,
	}

	app := fiber.New()
	app.Post("/api/user/reset-password/send", handleSendResetPassword(apiHelper, harukiCloudflare.NewClient(harukiCloudflare.Config{Bypass: true})))

	req := httptest.NewRequest(http.MethodPost, "/api/user/reset-password/send", strings.NewReader(`{"email":"recover@example.com","challengeToken":"bypass"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, fiber.StatusOK)
	}
	if gotMethod != "code" {
		t.Fatalf("got recovery method = %q, want %q", gotMethod, "code")
	}
	if gotEmail != "recover@example.com" {
		t.Fatalf("got recovery email = %q, want %q", gotEmail, "recover@example.com")
	}
}

// A mail that was not sent must not use up the user's few attempts.
func TestFailedResetMailReleasesTheRateLimit(t *testing.T) {
	miniRedis := miniredis.RunT(t)
	redisClient := goredis.NewClient(&goredis.Options{Addr: miniRedis.Addr()})
	defer redisClient.Close()
	kratosServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer kratosServer.Close()
	sessionHandler := harukiAPIHelper.NewSessionHandler(redisClient, "local-sign-key")
	sessionHandler.ConfigureIdentityProvider("kratos", kratosServer.URL, "", "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)
	apiHelper := &harukiAPIHelper.HarukiToolboxRouterHelpers{
		DBManager:      &database.HarukiToolboxDBManager{Redis: &harukiRedis.HarukiRedisManager{Redis: redisClient}},
		SessionHandler: sessionHandler,
	}
	app := fiber.New()
	app.Post("/send", handleSendResetPassword(apiHelper, harukiCloudflare.NewClient(harukiCloudflare.Config{Bypass: true})))
	for attempt := range resetPasswordSendTargetLimit + 1 {
		req := httptest.NewRequest(http.MethodPost, "/send", strings.NewReader(`{"email":"recover@example.com","challengeToken":"bypass"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != fiber.StatusInternalServerError {
			t.Fatalf("attempt %d: status = %d, want 500 every time", attempt+1, resp.StatusCode)
		}
	}
}

// ★ Once the new password is stored, the sessions opened with the old one end, even
// when the time of the request runs out in between.
func TestResetPasswordEndsSessionsAfterTheRequestDeadline(t *testing.T) {
	var endRequest context.CancelFunc
	kratos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.Method + " " + r.URL.Path {
		case "GET /self-service/recovery/api":
			_, _ = w.Write([]byte(`{"id":"flow"}`))
		case "POST /self-service/recovery":
			_, _ = w.Write([]byte(`{"state":"passed_challenge","session_token":"recovery"}`))
		case "GET /sessions/whoami":
			_, _ = w.Write([]byte(`{"active":true,"identity":{"id":"kid","traits":{"email":"u@example.com"}}}`))
		case "PATCH /admin/identities/kid":
			w.WriteHeader(http.StatusNoContent)
		case "DELETE /admin/identities/kid/sessions":
			endRequest()
			select {
			case <-r.Context().Done():
			case <-time.After(100 * time.Millisecond):
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		}
	}))
	t.Cleanup(kratos.Close)
	helper := newResetPasswordRateLimitHelper(t)
	helper.SessionHandler = harukiAPIHelper.NewSessionHandler(helper.RedisClient(), "")
	helper.SessionHandler.ConfigureIdentityProvider("kratos", kratos.URL, kratos.URL, "", "", true, true, 5*time.Second, nil)
	helper.SessionHandler.KratosIdentityResolver = func(context.Context, string, string) (string, error) { return "u", nil }

	app := fiber.New()
	app.Post("/", func(c fiber.Ctx) error {
		ctx, cancel := context.WithCancel(c.Context())
		defer cancel()
		endRequest = cancel
		c.SetContext(ctx)
		return handleResetPassword(helper)(c)
	})
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"email":"u@example.com","oneTimeSecret":"code","password":"new-password"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != fiber.StatusOK || strings.Contains(string(body), "failed") {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
}
