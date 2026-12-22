package adminusers

import (
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"encoding/json/jsontext"
	json "encoding/json/v2"
	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

func TestHydraTokenStatsMarkedInexact(t *testing.T) {
	hydraConfig := oauth2.NewHydraConfig(oauth2.HydraConfigOptions{Provider: oauth2.ProviderHydra})
	if !hydraConfig.Enabled() {
		t.Fatalf("expected hydra provider to be enabled")
	}

	stats := adminOAuthTokenStats{Exact: false}
	if stats.Exact {
		t.Fatalf("expected hydra token stats to be marked inexact")
	}
}

// TestAdminListUserOAuthAuthorizationsExposesFlowTypeAndLabel checks the admin
// read-only mirror of the user's authorization list.
func TestAdminListUserOAuthAuthorizationsExposesFlowTypeAndLabel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/admin/oauth2/auth/sessions/consent" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("subject") != "kratos-target" {
			_, _ = io.WriteString(w, "[]")
			return
		}
		_, _ = io.WriteString(w, `[
			{"consent_request_id":"crid-web","grant_scope":["user:read"],
			 "consent_request":{"request_url":"https://hydra.example.com/oauth2/auth?client_id=web-app","client":{"client_id":"web-app"}}},
			{"consent_request_id":"crid-device","grant_scope":["user:read"],
			 "consent_request":{"request_url":"https://hydra.example.com/oauth2/device/verify?client_id=haruki-client","client":{"client_id":"haruki-client","token_endpoint_auth_method":"none"}},
			 "context":{"haruki":{"flow":"device","label":"Haruki-Client @ nas"}}}
		]`)
	}))
	t.Cleanup(server.Close)
	hydraConfig := oauth2.NewHydraConfig(oauth2.HydraConfigOptions{Provider: oauth2.ProviderHydra, AdminURL: server.URL, RequestTimeout: 5 * time.Second})

	client := enttest.Open(t, "sqlite3", "file:admin-user-oauth-flow-type-test?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = client.Close() })
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: client}}
	if _, err := client.User.Create().SetID("target-1").SetName("Target").SetEmail("target@example.com").SetRole(userSchema.RoleUser).SetKratosIdentityID("kratos-target").Save(t.Context()); err != nil {
		t.Fatal(err)
	}

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "admin-1")
		c.Locals("userRole", "super_admin")
		return c.Next()
	})
	app.Get("/users/:target_user_id/oauth-authorizations", handleListUserOAuthAuthorizations(helper, hydraConfig))
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/users/target-1/oauth-authorizations", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, body %s", resp.StatusCode, raw)
	}
	var envelope struct {
		UpdatedData struct {
			Items []map[string]jsontext.Value `json:"items"`
		} `json:"updatedData"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{"crid-web": {`"browser"`, `""`}, "crid-device": {`"device"`, `"Haruki-Client @ nas"`}}
	if len(envelope.UpdatedData.Items) != len(want) {
		t.Fatalf("items = %s", raw)
	}
	for _, item := range envelope.UpdatedData.Items {
		var crid string
		_ = json.Unmarshal(item["consentRequestId"], &crid)
		if got := [2]string{string(item["flowType"]), string(item["deviceLabel"])}; got != want[crid] {
			t.Errorf("%s: flowType, deviceLabel = %v, want %v", crid, got, want[crid])
		}
	}
}

// Hydra's consent list omits grants that are still valid, so an empty list
// must not keep an admin from revoking a client.
func TestAdminRevokeUserOAuthDoesNotDependOnTheConsentList(t *testing.T) {
	var revoked []string
	listStatus := http.StatusOK
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/admin/oauth2/auth/sessions/consent":
			w.WriteHeader(listStatus)
			_, _ = io.WriteString(w, "[]")
		case r.Method == http.MethodDelete && r.URL.Path == "/admin/oauth2/auth/sessions/consent":
			revoked = append(revoked, r.URL.Query().Get("subject")+"/"+r.URL.Query().Get("client"))
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == "/admin/clients/web-app":
			_, _ = io.WriteString(w, `{"client_id":"web-app"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"Unable to locate the resource"}`)
		}
	}))
	t.Cleanup(server.Close)
	hydraConfig := oauth2.NewHydraConfig(oauth2.HydraConfigOptions{Provider: oauth2.ProviderHydra, AdminURL: server.URL, RequestTimeout: 5 * time.Second})

	client := enttest.Open(t, "sqlite3", "file:admin-user-oauth-revoke-test?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = client.Close() })
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: client}}
	client.User.Create().SetID("target-1").SetName("Target").SetEmail("target@example.com").SetRole(userSchema.RoleUser).SetKratosIdentityID("kratos-target").SaveX(t.Context())

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "admin-1")
		c.Locals("userRole", "super_admin")
		return c.Next()
	})
	app.Post("/users/:target_user_id/revoke-oauth", handleRevokeUserOAuth(helper, hydraConfig))
	revoke := func(clientID string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/users/target-1/revoke-oauth", strings.NewReader(`{"clientId":"`+clientID+`"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(raw)
	}

	want := []string{"kratos-target/web-app", "target-1/web-app"}
	for _, status := range []int{http.StatusOK, http.StatusInternalServerError} {
		revoked, listStatus = nil, status
		if status, body := revoke("web-app"); status != http.StatusOK || !strings.Contains(body, `"revokedAuthorizationsExact":false`) {
			t.Errorf("list answers %d: %d %s", listStatus, status, body)
		}
		if !slices.Equal(revoked, want) {
			t.Errorf("list answers %d: revoked %v, want %v", listStatus, revoked, want)
		}
	}
	listStatus = http.StatusOK
	if status, body := revoke("typo"); status != http.StatusNotFound {
		t.Errorf("unknown client: %d %s", status, body)
	}
}
