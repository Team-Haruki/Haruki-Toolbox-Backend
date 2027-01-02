package oauth2

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	harukiDatabase "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	goredis "github.com/redis/go-redis/v9"
)

// logoutTestServer stands in for Hydra's admin API and records what it was asked.
func logoutTestServer(t *testing.T, status int, body string) (*httptest.Server, *string, *string) {
	t.Helper()
	var gotPath, gotChallenge string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotChallenge = r.URL.Query().Get("logout_challenge")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if body != "" {
			_, _ = io.WriteString(w, body)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &gotPath, &gotChallenge
}

func TestHandleHydraGetLogoutRequestForwardsChallenge(t *testing.T) {
	srv, gotPath, gotChallenge := logoutTestServer(t, http.StatusOK,
		`{"challenge":"c1","subject":"user-1","sid":"s1","rp_initiated":true,"client":{"client_id":"example-site"}}`)
	cfg := harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{AdminURL: srv.URL})

	app := fiber.New()
	app.Get("/api/oauth2/logout", handleHydraGetLogoutRequest(cfg))

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/api/oauth2/logout?logout_challenge=c1", nil))
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if *gotPath != "/admin/oauth2/auth/requests/logout" {
		t.Fatalf("hydra path = %q", *gotPath)
	}
	if *gotChallenge != "c1" {
		t.Fatalf("challenge forwarded = %q, want c1", *gotChallenge)
	}
	body, _ := io.ReadAll(resp.Body)
	// The frontend keys its wording off client presence, so it has to survive.
	if !strings.Contains(string(body), "example-site") {
		t.Fatalf("client details missing from response: %s", body)
	}
}

func TestHandleHydraAcceptLogoutReturnsRedirect(t *testing.T) {
	srv, gotPath, _ := logoutTestServer(t, http.StatusOK, `{"redirect_to":"https://rp.example.com/after-logout"}`)
	cfg := harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{AdminURL: srv.URL})

	app := fiber.New()
	app.Post("/api/oauth2/logout/accept", handleHydraAcceptLogout(cfg))

	resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/api/oauth2/logout/accept?logout_challenge=c2", nil))
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if *gotPath != "/admin/oauth2/auth/requests/logout/accept" {
		t.Fatalf("hydra path = %q", *gotPath)
	}
	body, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(body), "https://rp.example.com/after-logout") {
		t.Fatalf("redirect_to missing: %s", body)
	}
}

// Hydra answers reject with 204 and no body. Decoding that as a redirect the way
// accept does would fail, so reject must not go through sendHydraAdminJSON.
func TestHandleHydraRejectLogoutToleratesEmptyBody(t *testing.T) {
	srv, gotPath, gotChallenge := logoutTestServer(t, http.StatusNoContent, "")
	cfg := harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{AdminURL: srv.URL})

	app := fiber.New()
	app.Post("/api/oauth2/logout/reject", handleHydraRejectLogout(cfg))

	resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/api/oauth2/logout/reject?logout_challenge=c3", nil))
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status = %d, want 200 — an empty 204 from Hydra must not surface as an error", resp.StatusCode)
	}
	if *gotPath != "/admin/oauth2/auth/requests/logout/reject" {
		t.Fatalf("hydra path = %q", *gotPath)
	}
	if *gotChallenge != "c3" {
		t.Fatalf("challenge forwarded = %q, want c3", *gotChallenge)
	}
}

func TestLogoutHandlersRequireChallenge(t *testing.T) {
	cfg := harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{AdminURL: "https://hydra.invalid"})
	app := fiber.New()
	app.Get("/api/oauth2/logout", handleHydraGetLogoutRequest(cfg))
	app.Post("/api/oauth2/logout/accept", handleHydraAcceptLogout(cfg))
	app.Post("/api/oauth2/logout/reject", handleHydraRejectLogout(cfg))

	for _, c := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/oauth2/logout"},
		{http.MethodPost, "/api/oauth2/logout/accept"},
		{http.MethodPost, "/api/oauth2/logout/reject"},
	} {
		resp, err := app.Test(httptest.NewRequest(c.method, c.path, nil))
		if err != nil {
			t.Fatalf("%s %s: %v", c.method, c.path, err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("%s %s status = %d, want 400 without a challenge", c.method, c.path, resp.StatusCode)
		}
		resp.Body.Close()
	}
}

func TestLogoutRequestsAreLimitedPerAddress(t *testing.T) {
	srv, _, _ := logoutTestServer(t, http.StatusOK, `{"redirect_to":"https://rp.example.com/","challenge":"c"}`)
	cfg := harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{AdminURL: srv.URL})
	rc := goredis.NewClient(&goredis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = rc.Close() })
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &harukiDatabase.HarukiToolboxDBManager{Redis: &harukiRedis.HarukiRedisManager{Redis: rc}}}
	helper.Router = fiber.New(fiber.Config{ProxyHeader: "X-Real-IP", TrustProxy: true, TrustProxyConfig: fiber.TrustProxyConfig{Proxies: []string{"0.0.0.0"}}})
	registerHydraOAuth2Routes(helper, cfg, DeviceFlowConfig{}, LoginPolicy{})

	send := func(address string) *http.Response {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/oauth2/logout/accept?logout_challenge=c", nil)
		req.Header.Set("X-Real-IP", address)
		resp, err := helper.Router.(*fiber.App).Test(req, fiber.TestConfig{Timeout: 30 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	// The window can roll over once while the test runs.
	refused := (*http.Response)(nil)
	for i := range 2*logoutRateLimitPerMinute + 1 {
		if resp := send("203.0.113.1"); resp.StatusCode != fiber.StatusOK {
			if i < logoutRateLimitPerMinute {
				t.Fatalf("request %d: status %d", i, resp.StatusCode)
			}
			refused = resp
			break
		}
	}
	if refused == nil || refused.StatusCode != fiber.StatusTooManyRequests || refused.Header.Get("Retry-After") == "" {
		t.Fatalf("no refusal after %d requests of one address: %+v", 2*logoutRateLimitPerMinute+1, refused)
	}
	if body, _ := io.ReadAll(refused.Body); !strings.Contains(string(body), `"code":"rate_limited"`) || !strings.Contains(string(body), `"message":"too many requests"`) {
		t.Fatalf("body = %s", body)
	}
	if resp := send("203.0.113.2"); resp.StatusCode != fiber.StatusOK {
		t.Fatalf("another address: status %d", resp.StatusCode)
	}
	// Signing out has to work without Redis.
	_ = rc.Close()
	if resp := send("203.0.113.1"); resp.StatusCode != fiber.StatusOK {
		t.Fatalf("without Redis: status %d", resp.StatusCode)
	}
}

func TestOverlongChallengesDoNotReachHydra(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		_, _ = io.WriteString(w, `{"redirect_to":"https://rp.example.com/"}`)
	}))
	defer srv.Close()
	cfg := harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{AdminURL: srv.URL})
	app := fiber.New(fiber.Config{ReadBufferSize: 64 << 10})
	app.Get("/logout", handleHydraGetLogoutRequest(cfg))
	app.Post("/logout/accept", handleHydraAcceptLogout(cfg))
	app.Get("/login", handleHydraGetLoginRequest(cfg, loginFreshness{}))
	app.Get("/consent", handleHydraGetConsentRequest(cfg, firstPartyClients{}))
	for _, target := range []struct{ method, path string }{
		{http.MethodGet, "/logout?logout_challenge="},
		{http.MethodPost, "/logout/accept?logout_challenge="},
		{http.MethodGet, "/login?login_challenge="},
		{http.MethodGet, "/consent?consent_challenge="},
	} {
		// The longest one is what a client with a very long state gets.
		for length, passed := range map[int]bool{maxChallengeBytes: true, maxChallengeBytes + 1: false} {
			calls = 0
			resp, err := app.Test(httptest.NewRequest(target.method, target.path+strings.Repeat("a", length), nil), fiber.TestConfig{Timeout: 30 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			if (calls > 0) != passed || !passed && (resp.StatusCode != fiber.StatusBadRequest || !strings.Contains(string(body), "challenge is too long")) {
				t.Errorf("%s with %d bytes: %d calls, %d %s", target.path, length, calls, resp.StatusCode, body)
			}
		}
	}
}
