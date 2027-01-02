package api

import (
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"

	botSecurityModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/botsecurity"
	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	uploadModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/upload"
	userGameBindingsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usergamebindings"
	userPasswordResetModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userpasswordreset"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformAuthHeader "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/authheader"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/idp"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"

	"github.com/gofiber/fiber/v3"
)

const testInternalAPIToken = "internal-api-route-test-token"

func testInternalAPIConfig(t *testing.T) oauth2Module.InternalAPIConfig {
	t.Helper()
	sum := sha256.Sum256([]byte(testInternalAPIToken))
	cfg, err := oauth2Module.ParseInternalAPIConfig(oauth2Module.InternalAPISettings{
		TokenSHA256: hex.EncodeToString(sum[:]),
		ClientID:    "station",
		Audience:    []string{"station"},
	})
	if err != nil {
		t.Fatalf("ParseInternalAPIConfig: %v", err)
	}
	return cfg
}

const testBotSecurityIngestToken = "bot-security-ingest-route-test-token"

func testBotSecurityIngestConfig(t *testing.T) botSecurityModule.IngestConfig {
	t.Helper()
	sum := sha256.Sum256([]byte(testBotSecurityIngestToken))
	cfg, err := botSecurityModule.ParseIngestConfig(hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatalf("ParseIngestConfig: %v", err)
	}
	return cfg
}

func testRecoveryHookConfig(t *testing.T) userPasswordResetModule.HookConfig {
	t.Helper()
	sum := sha256.Sum256([]byte("recovery-hook-route-test-token"))
	cfg, err := userPasswordResetModule.ParseHookConfig(hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatalf("ParseHookConfig: %v", err)
	}
	return cfg
}

const testInternalUploadToken = "internal-upload-route-test-token"

func testInternalUploadConfig(t *testing.T) uploadModule.InternalUploadConfig {
	t.Helper()
	sum := sha256.Sum256([]byte(testInternalUploadToken))
	cfg, err := uploadModule.ParseInternalUploadTokenSHA256(hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatalf("ParseInternalUploadTokenSHA256: %v", err)
	}
	return cfg
}

const testBindingCheckTokenValue = "binding-check-route-test-token"

func testBindingCheckToken(t *testing.T) platformAuthHeader.TokenHash {
	t.Helper()
	sum := sha256.Sum256([]byte(testBindingCheckTokenValue))
	token, err := platformAuthHeader.ParseTokenHash("test", hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatalf("ParseTokenHash: %v", err)
	}
	return token
}

func newRoutesApp(t *testing.T, internalAPI oauth2Module.InternalAPIConfig) *fiber.App {
	t.Helper()
	return newRoutesAppWith(t, internalAPI, botSecurityModule.IngestConfig{})
}

func newRoutesAppWith(t *testing.T, internalAPI oauth2Module.InternalAPIConfig, botSecurityIngest botSecurityModule.IngestConfig) *fiber.App {
	t.Helper()
	app := fiber.New()
	apiHelper := &harukiAPIHelper.HarukiToolboxRouterHelpers{
		Router:         app,
		DBManager:      &database.HarukiToolboxDBManager{},
		SessionHandler: harukiAPIHelper.NewSessionHandler(nil, ""),
	}
	RegisterRoutes(apiHelper, Dependencies{
		HydraConfig:       harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{}),
		OAuth2InternalAPI: internalAPI,
		BotSecurityIngest: botSecurityIngest,
	})
	return app
}

// The subscription module's private API guard must not sit in front of the
// introspection route: its own internal token decides, so a missing token gets
// the internal API's 401 body, not the private API's.
func TestInternalIntrospectNotShadowedByPrivateAPIGuard(t *testing.T) {
	app := newRoutesApp(t, testInternalAPIConfig(t))

	req := httptest.NewRequest(http.MethodPost, oauth2Module.InternalIntrospectPath, strings.NewReader("token=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUnauthorized || strings.TrimSpace(string(body)) != `{"error":"unauthorized"}` {
		t.Fatalf("status %d body %s, want 401 from the internal API itself", resp.StatusCode, body)
	}

	// The birthday-monitor routes keep their private API guard.
	req = httptest.NewRequest(http.MethodGet, "/internal/mysekai-birthday-events/e1", nil)
	req.Header.Set("Authorization", "Bearer "+testInternalAPIToken)
	resp, err = app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusOK {
		t.Fatalf("private API route answered 200 without the private API token")
	}
}

func TestInternalIntrospectDisabledWithoutToken(t *testing.T) {
	app := newRoutesApp(t, oauth2Module.InternalAPIConfig{})
	for _, route := range app.GetRoutes(true) {
		if strings.HasPrefix(route.Path, "/internal/oauth2") {
			t.Fatalf("%s %s registered without oauth2.internal_api.token_sha256", route.Method, route.Path)
		}
	}

	req := httptest.NewRequest(http.MethodPost, oauth2Module.InternalIntrospectPath, strings.NewReader("token=x"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Authorization", "Bearer "+testInternalAPIToken)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want 404 while the internal API is not configured", resp.StatusCode)
	}
}

// The ingest route answers with its own 401 (no private API guard, no
// Oathkeeper session) and is absent without its token hash.
func TestBotSecurityIngestRouteRegistration(t *testing.T) {
	app := newRoutesAppWith(t, oauth2Module.InternalAPIConfig{}, testBotSecurityIngestConfig(t))
	req := httptest.NewRequest(http.MethodPost, botSecurityModule.IngestPath, strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUnauthorized || strings.TrimSpace(string(body)) != `{"error":"unauthorized"}` {
		t.Fatalf("status %d body %s, want 401 from the ingest route itself", resp.StatusCode, body)
	}

	app = newRoutesApp(t, oauth2Module.InternalAPIConfig{})
	for _, route := range app.GetRoutes(true) {
		if strings.HasPrefix(route.Path, "/internal/bot-security") {
			t.Fatalf("%s %s registered without bot_security.ingest_token_sha256", route.Method, route.Path)
		}
	}
	req = httptest.NewRequest(http.MethodPost, botSecurityModule.IngestPath, strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+testBotSecurityIngestToken)
	resp, err = app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want 404 while ingestion is not configured", resp.StatusCode)
	}
}

// The internal upload route answers with its own 401 (no private API guard,
// no Oathkeeper session) and is absent without its token file.
func TestInternalUploadRouteRegistration(t *testing.T) {
	newApp := func(internalUpload uploadModule.InternalUploadConfig) *fiber.App {
		app := fiber.New()
		apiHelper := &harukiAPIHelper.HarukiToolboxRouterHelpers{
			Router:         app,
			DBManager:      &database.HarukiToolboxDBManager{},
			SessionHandler: harukiAPIHelper.NewSessionHandler(nil, ""),
		}
		RegisterRoutes(apiHelper, Dependencies{
			HydraConfig:    harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{}),
			InternalUpload: internalUpload,
		})
		return app
	}
	const path = "/internal/upload/jp/123/suite"

	app := newApp(testInternalUploadConfig(t))
	resp, err := app.Test(httptest.NewRequest(http.MethodPost, path, strings.NewReader("payload")))
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(body), `"error_code":"invalid_client_credentials"`) {
		t.Fatalf("status %d body %s, want 401 from the internal upload route itself", resp.StatusCode, body)
	}

	app = newApp(uploadModule.InternalUploadConfig{})
	for _, route := range app.GetRoutes(true) {
		if strings.HasPrefix(route.Path, "/internal/upload") {
			t.Fatalf("%s %s registered without internal_upload.token_sha256_file", route.Method, route.Path)
		}
	}
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("payload"))
	req.Header.Set("Authorization", "Bearer "+testInternalUploadToken)
	resp, err = app.Test(req)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status %d, want 404 while the internal upload is not configured", resp.StatusCode)
	}
}

// The binding check answers with its own 401 (no private API guard, no
// Oathkeeper session) and is absent without its token hash.
func TestBindingCheckRouteRegistration(t *testing.T) {
	post := func(token platformAuthHeader.TokenHash, authorization string) (int, string) {
		app := fiber.New()
		RegisterRoutes(&harukiAPIHelper.HarukiToolboxRouterHelpers{
			Router:         app,
			DBManager:      &database.HarukiToolboxDBManager{},
			SessionHandler: harukiAPIHelper.NewSessionHandler(nil, ""),
		}, Dependencies{
			HydraConfig:       harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{}),
			BindingCheckToken: token,
		})
		req := httptest.NewRequest(http.MethodPost, userGameBindingsModule.BindingCheckPath, strings.NewReader(`{}`))
		req.Header.Set("Authorization", authorization)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, strings.TrimSpace(string(body))
	}
	configured := testBindingCheckToken(t)
	if status, body := post(configured, "Bearer another-token"); status != http.StatusUnauthorized || body != `{"error":"unauthorized"}` {
		t.Fatalf("status %d body %s, want 401 from the route itself", status, body)
	}
	if status, body := post(configured, "Bearer "+testBindingCheckTokenValue); status != http.StatusBadRequest || body != `{"error":"invalid_request"}` {
		t.Fatalf("status %d body %s, want 400 for an empty question", status, body)
	}
	if status, _ := post(platformAuthHeader.TokenHash{}, "Bearer "+testBindingCheckTokenValue); status != http.StatusNotFound {
		t.Fatalf("status %d, want 404 while the binding check is not configured", status)
	}
}

// What RegisterIdentityRoutes registers is served on the internal port and
// nowhere else, and the internal port serves nothing else.
func TestIdentityRoutesOnlyOnTheInternalPort(t *testing.T) {
	status := func(app *fiber.App, method, path string) int {
		t.Helper()
		resp, err := app.Test(httptest.NewRequest(method, path, nil))
		if err != nil {
			t.Fatalf("app.Test: %v", err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}
	public := newRoutesAppWith(t, testInternalAPIConfig(t), testBotSecurityIngestConfig(t))
	for _, route := range public.GetRoutes(true) {
		if strings.HasPrefix(strings.ToLower(route.Path), IdentityRoutePrefix) {
			t.Errorf("%s %s is registered on the public port", route.Method, route.Path)
		}
	}

	internal := fiber.New()
	RegisterIdentityRoutes(internal, oauth2Module.LoginHookOptions{Store: idp.NewStore(nil, false), Token: "login-hook-token", FrontendURL: "https://toolbox.example.com"})
	routes := internal.GetRoutes(true)
	if !slices.ContainsFunc(routes, func(route fiber.Route) bool { return route.Path == IdentityRoutePrefix+oauth2Module.LoginHookPath }) {
		t.Fatalf("the internal port serves %v", routes)
	}
	for _, route := range routes {
		if !strings.HasPrefix(route.Path, IdentityRoutePrefix+"/") {
			t.Errorf("%s %s is not below %s, so the ingress does not relay it", route.Method, route.Path, IdentityRoutePrefix)
		}
		if got := status(public, route.Method, route.Path); got != http.StatusNotFound {
			t.Errorf("%s %s on the public port: %d", route.Method, route.Path, got)
		}
	}
	if got := status(internal, http.MethodGet, IdentityRoutePrefix+"/health"); got != http.StatusNoContent {
		t.Errorf("health on the internal port: %d", got)
	}
	if got := status(internal, http.MethodPost, IdentityRoutePrefix+oauth2Module.LoginHookPath); got != http.StatusUnauthorized {
		t.Errorf("a login hook without the token: %d", got)
	}
	for _, path := range []string{"/api/health", "/api/user/me", oauth2Module.InternalIntrospectPath} {
		if got := status(internal, http.MethodGet, path); got != http.StatusNotFound {
			t.Errorf("%s on the internal port: %d", path, got)
		}
	}

	caddyfile, err := os.ReadFile("../external/identity-ingress/Caddyfile")
	if err != nil {
		t.Fatal(err)
	}
	if want := "\n\t@identity path " + IdentityRoutePrefix + "/*\n"; !strings.Contains(string(caddyfile), want) {
		t.Errorf("the ingress does not relay %s/*", IdentityRoutePrefix)
	}
}
