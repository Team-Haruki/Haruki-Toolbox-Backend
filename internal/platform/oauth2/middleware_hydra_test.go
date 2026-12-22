package oauth2

import (
	"context"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"
)

func TestVerifyOAuth2TokenViaHydraIntrospection(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/oauth2/introspect" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		token := r.PostForm.Get("token")
		w.Header().Set("Content-Type", "application/json")
		switch token {
		case "token-active":
			_, _ = w.Write([]byte(`{"active":true,"sub":"u-1","client_id":"c-1","scope":"user:read bindings:read","token_use":"access_token"}`))
		case "token-missing-type":
			_, _ = w.Write([]byte(`{"active":true,"sub":"u-1","client_id":"c-1","scope":"user:read"}`))
		case "token-refresh":
			_, _ = w.Write([]byte(`{"active":true,"sub":"u-1","client_id":"c-1","scope":"user:read","token_use":"refresh_token"}`))
		case "token-missing-client":
			_, _ = w.Write([]byte(`{"active":true,"sub":"u-1","scope":"user:read","token_use":"access_token"}`))
		default:
			_, _ = w.Write([]byte(`{"active":false}`))
		}
	}))
	t.Cleanup(server.Close)

	hydraConfig := NewHydraConfig(HydraConfigOptions{AdminURL: server.URL, RequestTimeout: 5 * time.Second})

	app := fiber.New()
	app.Get("/ok", VerifyOAuth2Token(hydraConfig, nil, ScopeUserRead, nil), func(c fiber.Ctx) error {
		return c.JSON(fiber.Map{
			"userID":   c.Locals("userID"),
			"clientID": c.Locals("oauth2ClientID"),
		})
	})
	app.Get("/scope", VerifyOAuth2Token(hydraConfig, nil, ScopeGameDataRead, nil), func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodGet, "/ok", nil)
	req.Header.Set("Authorization", "Bearer token-active")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want %d", resp.StatusCode, fiber.StatusOK)
	}
	body, _ := io.ReadAll(resp.Body)
	var decoded map[string]string
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if decoded["userID"] != "u-1" {
		t.Fatalf("userID = %q, want %q", decoded["userID"], "u-1")
	}
	if decoded["clientID"] != "c-1" {
		t.Fatalf("clientID = %q, want %q", decoded["clientID"], "c-1")
	}

	req = httptest.NewRequest(http.MethodGet, "/scope", nil)
	req.Header.Set("Authorization", "Bearer token-active")
	resp, err = app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusForbidden {
		t.Fatalf("status = %d, want %d", resp.StatusCode, fiber.StatusForbidden)
	}

	req = httptest.NewRequest(http.MethodGet, "/ok", nil)
	req.Header.Set("Authorization", "Bearer token-inactive")
	resp, err = app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", resp.StatusCode, fiber.StatusUnauthorized)
	}

	for _, token := range []string{"token-missing-type", "token-refresh", "token-missing-client"} {
		req = httptest.NewRequest(http.MethodGet, "/ok", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err = app.Test(req)
		if err != nil {
			t.Fatalf("app.Test(%s) returned error: %v", token, err)
		}
		if resp.StatusCode != fiber.StatusUnauthorized {
			t.Fatalf("status for %s = %d, want %d", token, resp.StatusCode, fiber.StatusUnauthorized)
		}
	}
}

func TestVerifyOAuth2TokenSetsBearerChallengeOnMissingAuthorization(t *testing.T) {
	app := fiber.New()
	app.Get("/protected", VerifyOAuth2Token(NewHydraConfig(HydraConfigOptions{}), nil, ScopeUserRead, nil), func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNoContent)
	})

	req := httptest.NewRequest(http.MethodGet, "/protected", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("status = %d, want %d", resp.StatusCode, fiber.StatusUnauthorized)
	}
	if got := resp.Header.Get("WWW-Authenticate"); !strings.HasPrefix(got, "Bearer realm=") {
		t.Fatalf("WWW-Authenticate = %q, want bearer challenge", got)
	}
}

func TestVerifyOAuth2TokenScopesClientCheckerToMiddleware(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/oauth2/introspect" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"active":true,"sub":"u-1","client_id":"disabled-client","scope":"user:read","token_use":"access_token"}`))
	}))
	t.Cleanup(server.Close)

	hydraConfig := NewHydraConfig(HydraConfigOptions{AdminURL: server.URL, RequestTimeout: 5 * time.Second})

	checkedClientID := ""
	checker := func(_ context.Context, clientID string) (bool, error) {
		checkedClientID = clientID
		return false, nil
	}

	app := fiber.New()
	app.Get("/checked", VerifyOAuth2Token(hydraConfig, nil, ScopeUserRead, checker), func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNoContent)
	})
	app.Get("/unchecked", VerifyOAuth2Token(hydraConfig, nil, ScopeUserRead, nil), func(c fiber.Ctx) error {
		return c.SendStatus(fiber.StatusNoContent)
	})

	checkedReq := httptest.NewRequest(http.MethodGet, "/checked", nil)
	checkedReq.Header.Set("Authorization", "Bearer token-active")
	checkedResp, err := app.Test(checkedReq)
	if err != nil {
		t.Fatalf("checked app.Test returned error: %v", err)
	}
	if checkedResp.StatusCode != fiber.StatusUnauthorized {
		t.Fatalf("checked status = %d, want %d", checkedResp.StatusCode, fiber.StatusUnauthorized)
	}
	if checkedClientID != "disabled-client" {
		t.Fatalf("checked client id = %q, want disabled-client", checkedClientID)
	}

	uncheckedReq := httptest.NewRequest(http.MethodGet, "/unchecked", nil)
	uncheckedReq.Header.Set("Authorization", "Bearer token-active")
	uncheckedResp, err := app.Test(uncheckedReq)
	if err != nil {
		t.Fatalf("unchecked app.Test returned error: %v", err)
	}
	if uncheckedResp.StatusCode != fiber.StatusNoContent {
		t.Fatalf("unchecked status = %d, want %d", uncheckedResp.StatusCode, fiber.StatusNoContent)
	}
}

func TestAuthenticateUploadRequestDoesNotAdvanceChain(t *testing.T) {
	hydra := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"active":true,"sub":"actor","client_id":"client","scope":"game-data:write","token_use":"access_token"}`))
	}))
	defer hydra.Close()
	cfg := NewHydraConfig(HydraConfigOptions{AdminURL: hydra.URL, RequestTimeout: time.Second})
	for _, valid := range []bool{true, false} {
		app := fiber.New()
		app.Get("/", func(c fiber.Ctx) error {
			err := AuthenticateUploadRequest(c, cfg, nil, func(context.Context, string) (bool, error) { return valid, nil })
			if !valid {
				if err == nil {
					t.Error("disabled client allowed")
				}
				return c.SendStatus(401)
			}
			if err != nil {
				return err
			}
			if c.Locals("userID") != "actor" {
				t.Error("wrong actor")
			}
			return c.SendStatus(204)
		})
		req := httptest.NewRequest("GET", "/", nil)
		req.Header.Set("Authorization", "Bearer token")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		want := 204
		if !valid {
			want = 401
		}
		if resp.StatusCode != want {
			t.Fatal(resp.StatusCode)
		}
	}
}

// Whatever the timeout of a Hydra request is, one check does not take longer
// than its own.
func TestBearerCheckAnswers503WhenHydraStalls(t *testing.T) {
	t.Parallel()
	hydra := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm() // The server notices the end of the request once the body is read.
		<-r.Context().Done()
	}))
	t.Cleanup(hydra.Close)
	app := fiber.New()
	app.Get("/", VerifyOAuth2Token(NewHydraConfig(HydraConfigOptions{AdminURL: hydra.URL, RequestTimeout: time.Minute}), nil, ScopeUserRead, nil),
		func(c fiber.Ctx) error { return c.SendStatus(http.StatusNoContent) })
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer test-token")
	started := time.Now()
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if elapsed := time.Since(started); resp.StatusCode != http.StatusServiceUnavailable || elapsed > bearerCheckTimeout+3*time.Second {
		t.Fatalf("status %d after %v", resp.StatusCode, elapsed)
	}
}
