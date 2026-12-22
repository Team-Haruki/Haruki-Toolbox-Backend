package api

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
)

func newSessionTestRedisClient(t *testing.T) *redis.Client {
	t.Helper()

	srv, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run returned error: %v", err)
	}
	t.Cleanup(func() {
		srv.Close()
	})

	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	t.Cleanup(func() {
		_ = client.Close()
	})
	return client
}

func TestVerifySessionTokenRequiresConfiguredKratosProvider(t *testing.T) {
	handler := NewSessionHandler(newSessionTestRedisClient(t), "")

	app := fiber.New()
	app.Get("/api/user/:toolbox_user_id/profile", handler.VerifySessionToken, func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/user/u1/profile", nil)
	req.Header.Set("Authorization", "Bearer dummy-token")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusServiceUnavailable {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusServiceUnavailable)
	}

	var payload map[string]any
	if err := json.UnmarshalRead(resp.Body, &payload); err != nil {
		t.Fatalf("Decode returned error: %v", err)
	}
	if payload["message"] != "identity provider unavailable" {
		t.Fatalf("message = %v, want %q", payload["message"], "identity provider unavailable")
	}
}

func TestClearUserSessions(t *testing.T) {
	redisClient := newSessionTestRedisClient(t)
	if err := redisClient.Set(t.Context(), "u1:s1", "1", time.Hour).Err(); err != nil {
		t.Fatalf("redis.Set returned error: %v", err)
	}
	if err := redisClient.Set(t.Context(), "u1:s2", "1", time.Hour).Err(); err != nil {
		t.Fatalf("redis.Set returned error: %v", err)
	}
	if err := redisClient.Set(t.Context(), "u2:s1", "1", time.Hour).Err(); err != nil {
		t.Fatalf("redis.Set returned error: %v", err)
	}

	if err := ClearUserSessions(redisClient, "u1"); err != nil {
		t.Fatalf("ClearUserSessions returned error: %v", err)
	}

	remainingU1, err := redisClient.Keys(t.Context(), "u1:*").Result()
	if err != nil {
		t.Fatalf("redis.Keys returned error: %v", err)
	}
	if len(remainingU1) != 0 {
		t.Fatalf("remaining u1 keys = %v, want empty", remainingU1)
	}
	remainingU2, err := redisClient.Keys(t.Context(), "u2:*").Result()
	if err != nil {
		t.Fatalf("redis.Keys returned error: %v", err)
	}
	if len(remainingU2) != 1 {
		t.Fatalf("remaining u2 keys = %v, want 1 key", remainingU2)
	}
}

func TestClearUserSessionsWithNilRedisClient(t *testing.T) {
	if err := ClearUserSessionsWithContext(context.Background(), nil, "u1"); err == nil {
		t.Fatalf("expected nil redis client to fail")
	}
}

func TestAdminAssuranceRequiresTrustedAAL2(t *testing.T) {
	s := NewSessionHandler(nil, "")
	s.ConfigureAuthProxy(true, "X-Auth-Proxy-Secret", "test-fixture", "X-Kratos-Identity-Id", "", "", "", "")
	s.KratosIdentityResolver = func(context.Context, string, string) (string, error) { return "user", nil }
	app := fiber.New()
	app.Get("/admin", s.VerifySessionToken, RequireBrowserAAL2, func(c fiber.Ctx) error { return c.SendStatus(204) })
	for _, tc := range []struct {
		secret, aal string
		want        int
	}{
		{"test-fixture", "aal2", 204}, {"test-fixture", "aal1", 403}, {"test-fixture", "", 403}, {"", "aal2", 401},
	} {
		req := httptest.NewRequest(http.MethodGet, "/admin", nil)
		req.Header.Set("X-Auth-Proxy-Secret", tc.secret)
		req.Header.Set("X-Kratos-Identity-Id", "identity")
		req.Header.Set("X-Auth-Proxy-Session-Aal", tc.aal)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Fatalf("AAL %q returned %d, want %d", tc.aal, resp.StatusCode, tc.want)
		}
	}
}

// While the proxy secret is being changed both values open the door; without the
// second one the replaced secret is refused.
func TestVerifySessionTokenAcceptsThePreviousProxySecret(t *testing.T) {
	const current, previous = "proxy-secret-new", "proxy-secret-old"
	for _, tc := range []struct {
		name, current, previous, sent string
		want                          int
	}{
		{"current secret", current, previous, current, 204},
		{"previous secret", current, previous, previous, 204},
		{"another secret", current, previous, "proxy-secret-xyz", 401},
		{"no secret", current, previous, "", 401},
		{"replaced secret after the change", current, "", previous, 401},
		{"no secret after the change", current, "", "", 401},
		{"previous secret alone", "", previous, previous, 401},
	} {
		s := NewSessionHandler(nil, "")
		s.ConfigureAuthProxy(true, "", tc.current, "", "", "", "", "")
		s.ConfigureAuthProxyPreviousTrustedValue(" " + tc.previous + " ")
		s.KratosIdentityResolver = func(context.Context, string, string) (string, error) { return "user", nil }
		app := fiber.New()
		app.Get("/", s.VerifySessionToken, func(c fiber.Ctx) error { return c.SendStatus(204) })
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Auth-Proxy-Secret", tc.sent)
		req.Header.Set("X-Kratos-Identity-Id", "identity")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, resp.StatusCode, tc.want)
		}
	}
}

func TestVerifySessionTokenUsesTrustedAuthProxyHeaders(t *testing.T) {
	handler := NewSessionHandler(nil, "")
	handler.ConfigureAuthProxy(true, "X-Auth-Proxy-Secret", "proxy-secret", "X-Kratos-Identity-Id", "X-User-Name", "X-User-Email", "X-User-Email-Verified", "X-User-Id")
	// Identity is resolved from the Oathkeeper-vouched X-Kratos-Identity-Id; the
	// X-User-Id header is only accepted when it matches the resolved user.
	handler.KratosIdentityResolver = func(ctx context.Context, identityID string, email string) (string, error) {
		if identityID != "kratos-proxy-1" {
			t.Fatalf("identityID = %q, want %q", identityID, "kratos-proxy-1")
		}
		return "u-proxy", nil
	}

	app := fiber.New()
	app.Get("/api/user/:toolbox_user_id/profile", handler.VerifySessionToken, func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{
			"userID":        c.Locals("userID"),
			"identityID":    c.Locals("identityID"),
			"displayName":   c.Locals("displayName"),
			"emailVerified": c.Locals("emailVerified"),
		})
	})

	req := httptest.NewRequest(http.MethodGet, "/api/user/u-proxy/profile", nil)
	req.Header.Set("X-Auth-Proxy-Secret", "proxy-secret")
	req.Header.Set("X-User-Id", "u-proxy")
	req.Header.Set("X-Kratos-Identity-Id", "kratos-proxy-1")
	req.Header.Set("X-User-Name", "kratos-display-name")
	req.Header.Set("X-User-Email-Verified", "true")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
	}
	var payload map[string]any
	if err := json.UnmarshalRead(resp.Body, &payload); err != nil {
		t.Fatalf("Decode returned error: %v", err)
	}
	if payload["userID"] != "u-proxy" {
		t.Fatalf("userID = %v, want %q", payload["userID"], "u-proxy")
	}
	if payload["identityID"] != "kratos-proxy-1" {
		t.Fatalf("identityID = %v, want %q", payload["identityID"], "kratos-proxy-1")
	}
	if payload["displayName"] != "kratos-display-name" {
		t.Fatalf("displayName = %v, want %q", payload["displayName"], "kratos-display-name")
	}
	emailVerified, ok := payload["emailVerified"].(bool)
	if !ok {
		t.Fatalf("emailVerified type = %T, want bool", payload["emailVerified"])
	}
	if !emailVerified {
		t.Fatalf("emailVerified = %v, want %v", emailVerified, true)
	}
}

func TestVerifySessionTokenRejectsForgedAuthProxyUserIDHeader(t *testing.T) {
	// A client-forged X-User-Id (Oathkeeper does not vouch for it) that disagrees
	// with the identity-resolved user must be rejected, not trusted.
	handler := NewSessionHandler(nil, "")
	handler.ConfigureAuthProxy(true, "X-Auth-Proxy-Secret", "proxy-secret", "X-Kratos-Identity-Id", "X-User-Name", "X-User-Email", "X-User-Email-Verified", "X-User-Id")
	handler.KratosIdentityResolver = func(ctx context.Context, identityID string, email string) (string, error) {
		return "u-proxy", nil
	}

	app := fiber.New()
	app.Get("/api/user/:toolbox_user_id/profile", handler.VerifySessionToken, func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{"userID": c.Locals("userID")})
	})

	req := httptest.NewRequest(http.MethodGet, "/api/user/victim-admin/profile", nil)
	req.Header.Set("X-Auth-Proxy-Secret", "proxy-secret")
	req.Header.Set("X-Kratos-Identity-Id", "kratos-proxy-1")
	req.Header.Set("X-User-Id", "victim-admin") // forged: resolves to u-proxy, not victim-admin
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("status code = %d, want %d (forged X-User-Id must be rejected)", resp.StatusCode, fiber.StatusUnauthorized)
	}
}

func TestVerifySessionTokenRequiresTrustedAuthProxyWhenEnabled(t *testing.T) {
	handler := NewSessionHandler(nil, "")
	handler.ConfigureAuthProxy(true, "X-Auth-Proxy-Secret", "proxy-secret", "X-Kratos-Identity-Id", "X-User-Name", "X-User-Email", "X-User-Email-Verified", "X-User-Id")

	app := fiber.New()
	app.Get("/api/user/:toolbox_user_id/profile", handler.VerifySessionToken, func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/user/u1/profile", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusUnauthorized)
	}
	var payload map[string]any
	if err := json.UnmarshalRead(resp.Body, &payload); err != nil {
		t.Fatalf("Decode returned error: %v", err)
	}
	if payload["message"] != "missing auth proxy identity" {
		t.Fatalf("message = %v, want %q", payload["message"], "missing auth proxy identity")
	}
}

func TestVerifySessionTokenAuthProxyIgnoresInvalidEmailVerifiedHeader(t *testing.T) {
	handler := NewSessionHandler(nil, "")
	handler.ConfigureAuthProxy(true, "X-Auth-Proxy-Secret", "proxy-secret", "X-Kratos-Identity-Id", "X-User-Name", "X-User-Email", "X-User-Email-Verified", "X-User-Id")
	handler.KratosIdentityResolver = func(ctx context.Context, identityID string, email string) (string, error) {
		return "u-proxy", nil
	}

	app := fiber.New()
	app.Get("/api/user/:toolbox_user_id/profile", handler.VerifySessionToken, func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{
			"userID":        c.Locals("userID"),
			"emailVerified": c.Locals("emailVerified"),
		})
	})

	req := httptest.NewRequest(http.MethodGet, "/api/user/u-proxy/profile", nil)
	req.Header.Set("X-Auth-Proxy-Secret", "proxy-secret")
	req.Header.Set("X-User-Id", "u-proxy")
	req.Header.Set("X-Kratos-Identity-Id", "kratos-proxy-1")
	req.Header.Set("X-User-Email-Verified", "maybe")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
	}
	var payload map[string]any
	if err := json.UnmarshalRead(resp.Body, &payload); err != nil {
		t.Fatalf("Decode returned error: %v", err)
	}
	if value, exists := payload["emailVerified"]; !exists || value != nil {
		t.Fatalf("emailVerified should be nil when header is invalid, got exists=%v value=%v", exists, value)
	}
}
