package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
)

func TestTrustedBrowserOriginDropsPathAndDefaultPort(t *testing.T) {
	for raw, want := range map[string]string{
		"https://Toolbox.example.com:443/settings": "https://toolbox.example.com",
		"http://toolbox.example.com:80":            "http://toolbox.example.com",
		"https://toolbox.example.com:8443":         "https://toolbox.example.com:8443",
		"https://user@toolbox.example.com":         "",
		"ftp://toolbox.example.com":                "",
		"":                                         "",
	} {
		if got := TrustedBrowserOrigin(raw); got != want {
			t.Errorf("TrustedBrowserOrigin(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestVerifySessionTokenRejectsForeignPagesOnMutations(t *testing.T) {
	handler := NewSessionHandler(nil, "")
	handler.ConfigureAuthProxy(true, "X-Auth-Proxy-Secret", "test-fixture", "X-Kratos-Identity-Id", "", "", "", "")
	handler.KratosIdentityResolver = func(context.Context, string, string) (string, error) { return "user", nil }
	handler.ConfigureTrustedBrowserOrigins("https://toolbox.example.com/home", "https://dev.example.com")

	app := fiber.New()
	app.All("/api/user/me", handler.VerifySessionToken, func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNoContent)
	})

	const jsonType = "application/json"
	for _, tc := range []struct {
		name        string
		method      string
		origins     []string
		contentType string
		body        string
		want        int
	}{
		{"frontend", http.MethodPost, []string{"https://toolbox.example.com"}, jsonType, "{}", 204},
		{"configured extra origin", http.MethodPut, []string{"https://dev.example.com"}, jsonType, "{}", 204},
		{"upload bytes", http.MethodPost, []string{"https://toolbox.example.com"}, "application/octet-stream", "data", 204},
		{"no origin and no body", http.MethodDelete, nil, "", "", 204},
		{"no origin with json", http.MethodPatch, nil, jsonType, "{}", 204},
		{"form type without a body", http.MethodPost, []string{"https://toolbox.example.com"}, "application/x-www-form-urlencoded", "", 204},
		{"sibling subdomain", http.MethodPost, []string{"https://assets.example.com"}, jsonType, "{}", 403},
		{"sibling subdomain without a body", http.MethodDelete, []string{"https://assets.example.com"}, "", "", 403},
		{"opaque origin", http.MethodPost, []string{"null"}, jsonType, "{}", 403},
		{"two origins", http.MethodPost, []string{"https://toolbox.example.com", "https://assets.example.com"}, jsonType, "{}", 403},
		{"form body", http.MethodPost, nil, "application/x-www-form-urlencoded; charset=utf-8", "a=b", 415},
		{"multipart body", http.MethodPost, nil, "Multipart/Form-Data; boundary=x", "--x--", 415},
		{"text body", http.MethodPost, []string{"https://toolbox.example.com"}, "text/plain;charset=UTF-8", "{}", 415},
		{"foreign read", http.MethodGet, []string{"https://assets.example.com"}, "", "", 204},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/api/user/me", strings.NewReader(tc.body))
			req.Header.Set("X-Auth-Proxy-Secret", "test-fixture")
			req.Header.Set("X-Kratos-Identity-Id", "identity")
			// A bearer token is no exemption here: the proxy reads the cookie.
			req.Header.Set("Authorization", "Bearer anything")
			if tc.contentType != "" {
				req.Header.Set("Content-Type", tc.contentType)
			}
			for _, origin := range tc.origins {
				req.Header.Add("Origin", origin)
			}
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
		})
	}
}

// A WebSocket handshake is a GET, but the socket acts for the visitor.
func TestVerifySessionTokenRejectsForeignPagesOnWebSockets(t *testing.T) {
	handler := NewSessionHandler(nil, "")
	handler.ConfigureAuthProxy(true, "X-Auth-Proxy-Secret", "test-fixture", "X-Kratos-Identity-Id", "", "", "", "")
	handler.KratosIdentityResolver = func(context.Context, string, string) (string, error) { return "user", nil }
	handler.ConfigureTrustedBrowserOrigins("https://toolbox.example.com", "https://dev.example.com")

	app := fiber.New()
	app.Get("/api/inherit/captcha/ws", handler.VerifySessionToken, func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNoContent)
	})
	for origin, want := range map[string]int{
		"https://toolbox.example.com": 204,
		"https://dev.example.com":     204,
		"":                            204,
		"https://assets.example.com":  403,
		"null":                        403,
	} {
		for _, upgrade := range []string{"websocket", "WebSocket"} {
			req := httptest.NewRequest(http.MethodGet, "/api/inherit/captcha/ws", nil)
			req.Header.Set("X-Auth-Proxy-Secret", "test-fixture")
			req.Header.Set("X-Kratos-Identity-Id", "identity")
			req.Header.Set("Connection", "Upgrade")
			req.Header.Set("Upgrade", upgrade)
			if origin != "" {
				req.Header.Set("Origin", origin)
			}
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != want {
				t.Errorf("%s from %q: status = %d, want %d", upgrade, origin, resp.StatusCode, want)
			}
		}
	}
}

func TestVerifySessionTokenChecksOriginOnlyForCookieSessions(t *testing.T) {
	// Kratos is not configured, so a request that passes the check gets 503.
	handler := NewSessionHandler(newSessionTestRedisClient(t), "")
	handler.ConfigureTrustedBrowserOrigins("https://toolbox.example.com")

	app := fiber.New()
	app.Post("/api/user/me", handler.VerifySessionToken)

	for _, tc := range []struct {
		name   string
		header string
		value  string
		want   int
	}{
		{"cookie", "Cookie", "ory_kratos_session=x", 403},
		{"bearer", "Authorization", "Bearer token", 503},
		{"session header", "X-Session-Token", "token", 503},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/user/me", nil)
		req.Header.Set("Origin", "https://client.example.net")
		req.Header.Set(tc.header, tc.value)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.name, resp.StatusCode, tc.want)
		}
	}
}
