package admin

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	goredis "github.com/redis/go-redis/v9"
)

func TestSanitizePublicAPIAllowedKeys(t *testing.T) {
	t.Run("trim and dedupe", func(t *testing.T) {
		keys, err := sanitizePublicAPIAllowedKeys([]string{" foo ", "foo", "bar"})
		if err != nil {
			t.Fatalf("sanitizePublicAPIAllowedKeys returned error: %v", err)
		}
		if len(keys) != 2 {
			t.Fatalf("len(keys) = %d, want %d", len(keys), 2)
		}
		if keys[0] != "foo" || keys[1] != "bar" {
			t.Fatalf("unexpected keys: %#v", keys)
		}
	})

	t.Run("empty key rejected", func(t *testing.T) {
		if _, err := sanitizePublicAPIAllowedKeys([]string{"ok", ""}); err == nil {
			t.Fatalf("expected error for empty key")
		}
	})
}

func TestHandleUpdatePublicAPIAllowedKeys(t *testing.T) {
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{}
	helper.SetAllowedKeys([]string{"initial"})

	app := fiber.New()
	app.Put("/", handleUpdatePublicAPIAllowedKeys(helper))

	payload := map[string]any{
		"publicApiAllowedKeys": []string{" key-a ", "key-b", "key-a"},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("json.Marshal returned error: %v", err)
	}

	req := httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
	}

	updatedKeys := helper.GetAllowedKeys()
	if len(updatedKeys) != 2 || updatedKeys[0] != "key-a" || updatedKeys[1] != "key-b" {
		t.Fatalf("helper keys not updated as expected: %#v", updatedKeys)
	}
}

func TestHandleUpdatePublicAPIAllowedKeysRejectsEmpty(t *testing.T) {
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{}
	app := fiber.New()
	app.Put("/", handleUpdatePublicAPIAllowedKeys(helper))

	payload := map[string]any{
		"publicApiAllowedKeys": []string{"valid", "   "},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("json.Marshal returned error: %v", err)
	}

	req := httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusBadRequest {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
	}
}

func TestSanitizeOptionalRuntimeSecret(t *testing.T) {
	t.Run("nil accepted", func(t *testing.T) {
		got, err := sanitizeOptionalRuntimeSecret(nil, "token")
		if err != nil {
			t.Fatalf("sanitizeOptionalRuntimeSecret returned error: %v", err)
		}
		if got != nil {
			t.Fatalf("got = %#v, want nil", got)
		}
	})

	t.Run("trim value", func(t *testing.T) {
		raw := "  abc  "
		got, err := sanitizeOptionalRuntimeSecret(&raw, "token")
		if err != nil {
			t.Fatalf("sanitizeOptionalRuntimeSecret returned error: %v", err)
		}
		if got == nil || *got != "abc" {
			t.Fatalf("got = %#v, want abc", got)
		}
	})

	t.Run("empty rejected", func(t *testing.T) {
		raw := "   "
		if _, err := sanitizeOptionalRuntimeSecret(&raw, "token"); err == nil {
			t.Fatalf("expected error for empty secret")
		}
	})
}

func TestHandleUpdateRuntimeConfig(t *testing.T) {
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{
		PrivateAPIToken:     "old-token",
		PrivateAPIUserAgent: "old-agent",
	}
	helper.SetAllowedKeys([]string{"old-key"})

	app := fiber.New()
	app.Put("/", handleUpdateRuntimeConfig(helper))

	payload := map[string]any{
		"publicApiAllowedKeys": []string{" key-a ", "key-b"},
		"privateApiToken":      "new-token",
		"privateApiUserAgent":  "new-agent",
		// The shared-key HarukiProxy settings and the key that signed webhook
		// tokens are gone; an old admin client that still sends them is not
		// refused.
		"harukiProxySecret": "ignored",
		"webhookJwtSecret":  "ignored",
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("json.Marshal returned error: %v", err)
	}

	req := httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
	}

	privateAPIToken, privateAPIUserAgent := helper.GetPrivateAPIAuth()
	if privateAPIToken != "new-token" || privateAPIUserAgent != "new-agent" {
		t.Fatalf("private api runtime config not updated: token=%q ua=%q", privateAPIToken, privateAPIUserAgent)
	}
	if len(helper.GetAllowedKeys()) != 2 {
		t.Fatalf("public api keys not updated: %#v", helper.GetAllowedKeys())
	}
	// The device flow switch was never written, so its effective value is off.
	if got := decodeRuntimeConfigResponse(t, resp); got.OAuth2DeviceFlowEnabled == nil || *got.OAuth2DeviceFlowEnabled {
		t.Fatalf("oauth2DeviceFlowEnabled = %v, want false", got.OAuth2DeviceFlowEnabled)
	}
}

type runtimeConfigTestView struct {
	OAuth2DeviceFlowEnabled *bool `json:"oauth2DeviceFlowEnabled"`
	DiagnosticsEnabled      *bool `json:"diagnosticsEnabled"`
}

// decodeRuntimeConfigResponse returns updatedData; a nil switch means the
// response omitted the field.
func decodeRuntimeConfigResponse(t *testing.T, resp *http.Response) runtimeConfigTestView {
	t.Helper()
	var decoded struct {
		UpdatedData runtimeConfigTestView `json:"updatedData"`
	}
	if err := json.UnmarshalRead(resp.Body, &decoded); err != nil {
		t.Fatalf("decode runtime config response: %v", err)
	}
	return decoded.UpdatedData
}

func TestHandleUpdateRuntimeConfigDiagnosticsSwitch(t *testing.T) {
	helper, redisManager := newAdminConfigRedisHelper(t)
	other := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{Redis: redisManager}}
	app := fiber.New()
	app.Put("/", handleUpdateRuntimeConfig(helper))
	app.Get("/", handleGetRuntimeConfig(helper))
	// Omitting the field keeps the switch; before the first change it is off.
	for _, tc := range []struct {
		method, body string
		want         bool
	}{
		{http.MethodGet, "", false},
		{http.MethodPut, `{"diagnosticsEnabled":true}`, true},
		{http.MethodPut, `{"privateApiUserAgent":"agent"}`, true},
		{http.MethodGet, "", true},
		{http.MethodPut, `{"diagnosticsEnabled":false}`, false},
	} {
		req := httptest.NewRequest(tc.method, "/", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		if got := decodeRuntimeConfigResponse(t, resp).DiagnosticsEnabled; resp.StatusCode != fiber.StatusOK || got == nil || *got != tc.want {
			t.Errorf("%s %s answered %d with %v, want %t", tc.method, tc.body, resp.StatusCode, got, tc.want)
		}
		if snapshot, err := other.CurrentRuntimeConfig(t.Context()); err != nil || snapshot.DiagnosticsSwitchOn() != tc.want {
			t.Errorf("after %s %s another instance sees %t, %v", tc.method, tc.body, snapshot.DiagnosticsSwitchOn(), err)
		}
	}
}

func TestHandleUpdateRuntimeConfigDeviceFlowSwitch(t *testing.T) {
	helper, redisManager := newAdminConfigRedisHelper(t)
	other := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{Redis: redisManager}}

	app := fiber.New()
	app.Put("/", handleUpdateRuntimeConfig(helper))
	app.Get("/", handleGetRuntimeConfig(helper))
	put := func(body string) runtimeConfigTestView {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/", bytes.NewReader([]byte(body)))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}
		return decodeRuntimeConfigResponse(t, resp)
	}

	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	if got := decodeRuntimeConfigResponse(t, resp).OAuth2DeviceFlowEnabled; got == nil || *got {
		t.Fatalf("GET before any write = %v, want false", got)
	}

	if got := put(`{"oauth2DeviceFlowEnabled":true}`).OAuth2DeviceFlowEnabled; got == nil || !*got {
		t.Fatalf("PUT true answered %v", got)
	}
	if !other.GetOAuth2DeviceFlowEnabled() {
		t.Fatal("another instance does not see the switch on")
	}
	// Omitting the field keeps it.
	if got := put(`{"privateApiUserAgent":"agent"}`).OAuth2DeviceFlowEnabled; got == nil || !*got {
		t.Fatalf("PUT without the field answered %v, want true", got)
	}
	if got := put(`{"oauth2DeviceFlowEnabled":false}`).OAuth2DeviceFlowEnabled; got == nil || *got {
		t.Fatalf("PUT false answered %v", got)
	}
	if other.GetOAuth2DeviceFlowEnabled() {
		t.Fatal("another instance still sees the switch on")
	}
}

func newAdminConfigRedisHelper(t *testing.T) (*harukiAPIHelper.HarukiToolboxRouterHelpers, *harukiRedis.HarukiRedisManager) {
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
		DBManager: &database.HarukiToolboxDBManager{
			Redis: redisManager,
		},
	}
	return helper, redisManager
}

func TestHandleUpdatePublicAPIAllowedKeysClearsPublicCache(t *testing.T) {
	helper, redisManager := newAdminConfigRedisHelper(t)
	cacheKey := harukiRedis.BuildGameDataCacheKey("public", "jp", "suite", 1001, "key-a")
	if err := redisManager.SetCache(t.Context(), cacheKey, map[string]any{"x": 1}, time.Minute); err != nil {
		t.Fatalf("seed cache returned error: %v", err)
	}

	app := fiber.New()
	app.Put("/", handleUpdatePublicAPIAllowedKeys(helper))

	body, err := json.Marshal(map[string]any{
		"publicApiAllowedKeys": []string{"key-a"},
	})
	if err != nil {
		t.Fatalf("json.Marshal returned error: %v", err)
	}
	req := httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
	}

	exists, err := redisManager.Redis.Exists(t.Context(), cacheKey).Result()
	if err != nil {
		t.Fatalf("Exists returned error: %v", err)
	}
	if exists != 0 {
		t.Fatalf("expected public cache entry to be cleared")
	}
}

func TestHandleUpdateRuntimeConfigPropagatesAcrossHelpers(t *testing.T) {
	helper1, redisManager := newAdminConfigRedisHelper(t)
	helper2 := &harukiAPIHelper.HarukiToolboxRouterHelpers{
		DBManager: &database.HarukiToolboxDBManager{
			Redis: redisManager,
		},
	}

	app := fiber.New()
	app.Put("/", handleUpdateRuntimeConfig(helper1))

	body, err := json.Marshal(map[string]any{
		"publicApiAllowedKeys": []string{"shared-key"},
		"privateApiToken":      "shared-private-token",
	})
	if err != nil {
		t.Fatalf("json.Marshal returned error: %v", err)
	}
	req := httptest.NewRequest(http.MethodPut, "/", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
	}

	privateAPIToken, _ := helper2.GetPrivateAPIAuth()
	if privateAPIToken != "shared-private-token" {
		t.Fatalf("helper2 private api token = %q, want %q", privateAPIToken, "shared-private-token")
	}
	keys := helper2.GetAllowedKeys()
	if len(keys) != 1 || keys[0] != "shared-key" {
		t.Fatalf("helper2 public api keys = %#v, want [shared-key]", keys)
	}
}

func TestConnectionsSettings(t *testing.T) {
	end := "2027-04-01T00:00:00Z"
	service := runtimeconfig.New(runtimeconfig.Snapshot{}, nil)
	for _, step := range []struct {
		payload string
		mode    string
		users   string
		end     string
	}{
		{`{"webhookEnabled":true}`, "off", "", ""},
		{`{"connectionsTrialUserIds":["b"," a ","b"]}`, "off", "a,b", ""},
		{`{"connectionsMode":"trial","legacyGrantsEndAt":"` + end + `"}`, "trial", "a,b", end},
		{`{"connectionsMode":"on","legacyGrantsEndAt":null}`, "on", "a,b", end},
		{`{"connectionsTrialUserIds":[],"legacyGrantsEndAt":""}`, "on", "", ""},
	} {
		var payload runtimeConfigPayload
		if err := json.Unmarshal([]byte(step.payload), &payload); err != nil {
			t.Fatalf("%s: %v", step.payload, err)
		}
		var update runtimeconfig.Update
		if err := payload.connectionsPayload.apply(&update); err != nil {
			t.Fatalf("%s: %v", step.payload, err)
		}
		if err := service.Update(t.Context(), update); err != nil {
			t.Fatal(err)
		}
		snapshot, _ := service.Current(t.Context())
		settings := snapshot.ConnectionSettings()
		at := ""
		if settings.LegacyGrantsEndAt != nil {
			at = settings.LegacyGrantsEndAt.Format(time.RFC3339)
		}
		if settings.Mode != step.mode || strings.Join(settings.TrialUserIDs, ",") != step.users || at != step.end {
			t.Errorf("%s: %+v", step.payload, settings)
		}
	}
	for _, wrong := range []string{`{"connectionsMode":"ON"}`, `{"connectionsMode":""}`, `{"connectionsTrialUserIds":[""]}`} {
		var payload runtimeConfigPayload
		if err := json.Unmarshal([]byte(wrong), &payload); err != nil {
			t.Fatal(err)
		}
		if err := payload.connectionsPayload.apply(new(runtimeconfig.Update)); err == nil {
			t.Errorf("%s was accepted", wrong)
		}
	}
	if err := json.Unmarshal([]byte(`{"legacyGrantsEndAt":"tomorrow"}`), new(runtimeConfigPayload)); err == nil {
		t.Error("a date that is none was accepted")
	}
}

// Under load the settings can be written although reading them takes too long.
// Switching connections off must work then.
func TestSwitchingConnectionsOffNeedsNoRead(t *testing.T) {
	store := &writeOnlyStore{}
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{RuntimeConfig: runtimeconfig.New(runtimeconfig.Snapshot{}, store)}
	app := fiber.New()
	app.Put("/", handleUpdateRuntimeConfig(helper))
	req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(`{"connectionsMode":"off"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || store.update.ConnectionsMode == nil || *store.update.ConnectionsMode != "off" ||
		store.update.ConnectionsTrialUserIDs != nil || store.update.LegacyGrantsEndAt != nil {
		t.Errorf("%d, written: %+v", resp.StatusCode, store.update)
	}
}

// Switching connections on would revive grants that open nothing now.
func TestConnectionsAreNotSwitchedOnWithDormantGrants(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	db.User.Create().SetID("alice").SetName("alice").SetEmail("alice@example.com").ExecX(t.Context())
	db.AuthorizeSocialPlatformInfo.Create().SetUserID("alice").SetPlatform("qq").SetPlatformUserID("55555").SetPlatformID(1).ExecX(t.Context())
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{
		RuntimeConfig: runtimeconfig.New(runtimeconfig.Snapshot{}, nil),
		DBManager:     &database.HarukiToolboxDBManager{DB: db},
	}
	app := fiber.New()
	app.Put("/", handleUpdateRuntimeConfig(helper))
	put := func(payload string, wantStatus int, wantBody string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPut, "/", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if body, _ := io.ReadAll(resp.Body); resp.StatusCode != wantStatus || !strings.Contains(string(body), wantBody) {
			t.Errorf("%s: %d %s", payload, resp.StatusCode, body)
		}
	}
	const refused = `"updatedData":{"code":"dormant_grants","count":1}`
	put(`{"connectionsMode":"on"}`, http.StatusConflict, refused)
	put(`{"connectionsMode":"trial","connectionsTrialUserIds":["alice"]}`, http.StatusConflict, refused)
	put(`{"connectionsMode":"trial","connectionsTrialUserIds":["bob"]}`, http.StatusOK, `"connectionsMode":"trial"`)
	put(`{"connectionsTrialUserIds":["alice","bob"]}`, http.StatusConflict, refused)
	put(`{"webhookEnabled":true}`, http.StatusOK, `"connectionsTrialUserIds":["bob"]`)
	db.AuthorizeSocialPlatformInfo.Delete().ExecX(t.Context())
	put(`{"connectionsMode":"on"}`, http.StatusOK, `"connectionsMode":"on"`)
}

type writeOnlyStore struct{ update runtimeconfig.Update }

func (s *writeOnlyStore) Load(context.Context) (runtimeconfig.Snapshot, bool, error) {
	return runtimeconfig.Snapshot{}, false, context.DeadlineExceeded
}

func (s *writeOnlyStore) Apply(_ context.Context, update runtimeconfig.Update, _ runtimeconfig.Snapshot) (runtimeconfig.Snapshot, error) {
	s.update = update
	return runtimeconfig.Snapshot{}, nil
}
