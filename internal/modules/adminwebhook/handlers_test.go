package adminwebhook

import (
	"context"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"

	webhookModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/webhook"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

func newAdminWebhookTestHelper(t *testing.T) *harukiAPIHelper.HarukiToolboxRouterHelpers {
	t.Helper()

	client := enttest.Open(t, "sqlite3", "file:admin-webhook-test?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() {
		_ = client.Close()
	})

	return &harukiAPIHelper.HarukiToolboxRouterHelpers{
		DBManager:        &database.HarukiToolboxDBManager{DB: client},
		WebhookJWTSecret: "test-webhook-secret",
	}
}

func newAdminWebhookTestApp() *fiber.App {
	app := fiber.New(fiber.Config{JSONEncoder: jsoncodec.Marshal, JSONDecoder: jsoncodec.Unmarshal})
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "admin-1")
		c.Locals("userRole", "super_admin")
		return c.Next()
	})
	return app
}

func TestAdminWebhookListRejectsPlainAdminBeforeReadingSecrets(t *testing.T) {
	helper := newAdminWebhookTestHelper(t)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "admin-1")
		c.Locals("userRole", "admin")
		return c.Next()
	})
	app.Get("/webhooks", handleListAdminWebhooks(helper))

	response, err := app.Test(httptest.NewRequest(http.MethodGet, "/webhooks", nil))
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != fiber.StatusForbidden {
		t.Fatalf("status code = %d, want %d", response.StatusCode, fiber.StatusForbidden)
	}
}

func TestAdminWebhookSettingsHandlers(t *testing.T) {
	helper := newAdminWebhookTestHelper(t)
	app := newAdminWebhookTestApp()
	app.Get("/settings", handleGetAdminWebhookSettings(helper))
	app.Put("/settings", handleUpdateAdminWebhookSettings(helper))

	req := httptest.NewRequest(http.MethodGet, "/settings", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
	}

	req = httptest.NewRequest(http.MethodPut, "/settings", strings.NewReader(`{"enabled":false,"jwtSecret":"secret-1"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err = app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
	}
	if helper.GetWebhookEnabled() {
		t.Fatalf("webhook enabled should be false after update")
	}
	if helper.GetWebhookJWTSecret() != "secret-1" {
		t.Fatalf("webhook secret = %q, want %q", helper.GetWebhookJWTSecret(), "secret-1")
	}
}

func TestAdminWebhookCRUDHandlers(t *testing.T) {
	helper := newAdminWebhookTestHelper(t)
	app := newAdminWebhookTestApp()
	app.Get("/webhooks", handleListAdminWebhooks(helper))
	app.Post("/webhooks", handleCreateAdminWebhook(helper))
	app.Put("/webhooks/:webhook_id", handleUpdateAdminWebhook(helper))
	app.Delete("/webhooks/:webhook_id", handleDeleteAdminWebhook(helper))
	app.Get("/webhooks/:webhook_id/subscribers", handleListAdminWebhookSubscribers(helper))

	createReq := httptest.NewRequest(http.MethodPost, "/webhooks", strings.NewReader(`{"callbackUrl":"https://93.184.216.34/callback","bearer":"bearer-1"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if createResp.StatusCode != fiber.StatusOK {
		t.Fatalf("create status code = %d, want %d", createResp.StatusCode, fiber.StatusOK)
	}

	var createBody struct {
		UpdatedData adminWebhookMutationResponse `json:"updatedData"`
	}
	if err := json.UnmarshalRead(createResp.Body, &createBody); err != nil {
		t.Fatalf("decode create response returned error: %v", err)
	}
	if createBody.UpdatedData.Webhook.ID != "1" {
		t.Fatalf("created webhook id = %q, want %q", createBody.UpdatedData.Webhook.ID, "1")
	}
	if createBody.UpdatedData.Webhook.Credential == "" {
		t.Fatalf("expected generated credential")
	}
	if !createBody.UpdatedData.Webhook.Enabled {
		t.Fatalf("created webhook should default to enabled")
	}
	if createBody.UpdatedData.Token == "" {
		t.Fatalf("expected token to be returned on create")
	}
	if createBody.UpdatedData.TokenHeaderName != webhookModule.TokenHeaderName {
		t.Fatalf("token header name = %q, want %q", createBody.UpdatedData.TokenHeaderName, webhookModule.TokenHeaderName)
	}

	if err := helper.DBManager.DB.AddWebhookPushUser(context.Background(), "123", "jp", "suite", "1"); err != nil {
		t.Fatalf("AddWebhookPushUser returned error: %v", err)
	}
	if err := helper.DBManager.DB.AddWebhookPushUser(t.Context(), "124", "jp", "suite", "1"); err != nil {
		t.Fatal(err)
	}

	listReq := httptest.NewRequest(http.MethodGet, "/webhooks", nil)
	listResp, err := app.Test(listReq)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if listResp.StatusCode != fiber.StatusOK {
		t.Fatalf("list status code = %d, want %d", listResp.StatusCode, fiber.StatusOK)
	}

	subsReq := httptest.NewRequest(http.MethodGet, "/webhooks/1/subscribers?page_size=1", nil)
	subsResp, err := app.Test(subsReq)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if subsResp.StatusCode != fiber.StatusOK {
		t.Fatalf("subscribers status code = %d, want %d", subsResp.StatusCode, fiber.StatusOK)
	}
	var page struct {
		Data adminWebhookSubscribersResponse `json:"updatedData"`
	}
	if err := json.UnmarshalRead(subsResp.Body, &page); err != nil || page.Data.Total != 2 || page.Data.NextBeforeID == 0 || len(page.Data.Items) != 1 || page.Data.Items[0].UserID != "124" {
		t.Fatalf("first subscriber page = %#v, %v", page.Data, err)
	}
	_ = subsResp.Body.Close()
	subsResp, err = app.Test(httptest.NewRequest(http.MethodGet, "/webhooks/1/subscribers?page_size=1&before_id="+strconv.Itoa(page.Data.NextBeforeID), nil))
	if err != nil {
		t.Fatal(err)
	}
	defer subsResp.Body.Close()
	raw, err := io.ReadAll(subsResp.Body)
	if err != nil || subsResp.StatusCode != fiber.StatusOK {
		t.Fatalf("terminal subscriber page status = %d, err = %v", subsResp.StatusCode, err)
	}
	if strings.Contains(string(raw), `"nextBeforeId":`) {
		t.Fatal("terminal subscriber page returned a cursor")
	}
	page.Data = adminWebhookSubscribersResponse{}
	if err := json.Unmarshal(raw, &page); err != nil || page.Data.Total != 2 || page.Data.NextBeforeID != 0 || len(page.Data.Items) != 1 || page.Data.Items[0].UserID != "123" {
		t.Fatalf("second subscriber page = %#v, %v", page.Data, err)
	}
	for _, query := range []string{"before_id=0", "page_size=invalid", "page_size=501"} {
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/webhooks/1/subscribers?"+query, nil))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Fatalf("subscribers with %q returned %d, want 400", query, resp.StatusCode)
		}
	}

	updateReq := httptest.NewRequest(http.MethodPut, "/webhooks/1", strings.NewReader(`{"callbackUrl":"https://93.184.216.34/updated","credential":"cred-2","enabled":false,"clearBearer":true}`))
	updateReq.Header.Set("Content-Type", "application/json")
	updateResp, err := app.Test(updateReq)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if updateResp.StatusCode != fiber.StatusOK {
		t.Fatalf("update status code = %d, want %d", updateResp.StatusCode, fiber.StatusOK)
	}
	var updateBody struct {
		UpdatedData adminWebhookMutationResponse `json:"updatedData"`
	}
	if err := json.UnmarshalRead(updateResp.Body, &updateBody); err != nil {
		t.Fatalf("decode update response returned error: %v", err)
	}
	if updateBody.UpdatedData.Token == "" {
		t.Fatalf("expected token to be returned on update")
	}

	row, err := helper.DBManager.DB.WebhookEndpoint.Get(context.Background(), "1")
	if err != nil {
		t.Fatalf("query webhook endpoint returned error: %v", err)
	}
	if row.Credential != "cred-2" {
		t.Fatalf("credential = %q, want %q", row.Credential, "cred-2")
	}
	if row.CallbackURL != "https://93.184.216.34/updated" {
		t.Fatalf("callback url = %q, want %q", row.CallbackURL, "https://93.184.216.34/updated")
	}
	if row.Enabled {
		t.Fatalf("expected webhook to be disabled after update")
	}
	if row.Bearer != nil {
		t.Fatalf("expected bearer to be cleared")
	}

	deleteReq := httptest.NewRequest(http.MethodDelete, "/webhooks/1", nil)
	deleteResp, err := app.Test(deleteReq)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if deleteResp.StatusCode != fiber.StatusOK {
		t.Fatalf("delete status code = %d, want %d", deleteResp.StatusCode, fiber.StatusOK)
	}
}

func TestAdminWebhookAnswersKeepSecretsBack(t *testing.T) {
	helper := newAdminWebhookTestHelper(t)
	helper.DBManager.DB.User.Create().SetID("admin-1").SetName("admin-1").SetEmail("admin-1@example.test").SetRole(userSchema.RoleSuperAdmin).ExecX(t.Context())
	app := newAdminWebhookTestApp()
	reauth := http.StatusOK
	RegisterAdminWebhookRoutes(helper, app, func(c fiber.Ctx) error {
		if reauth != http.StatusOK {
			return c.SendStatus(reauth)
		}
		return c.Next()
	})
	const credential, bearer = "0123456789abcdef0123456789abcdef", "partner-bearer"
	send := func(method, path, body string, want int) (string, adminWebhookMutationResponse) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s %s returned %d, want %d: %s (%v)", method, body, resp.StatusCode, want, raw, err)
		}
		var decoded struct {
			UpdatedData adminWebhookMutationResponse `json:"updatedData"`
		}
		if want == http.StatusOK {
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
		}
		if strings.Contains(string(raw), credential) || strings.Contains(string(raw), bearer) {
			t.Fatalf("%s %s exposes a secret: %s", method, path, raw)
		}
		return string(raw), decoded.UpdatedData
	}

	const create = `{"id":"partner","callbackUrl":"https://93.184.216.34/callback","credential":"` + credential + `","bearer":"` + bearer + `"}`
	reauth = http.StatusTeapot
	send(http.MethodPost, "/webhooks", create, http.StatusTeapot)
	send(http.MethodPut, "/webhooks/partner", `{"enabled":false}`, http.StatusTeapot)
	reauth = http.StatusOK

	_, created := send(http.MethodPost, "/webhooks", create, http.StatusOK)
	if created.Token == "" || !created.Webhook.BearerSet {
		t.Fatalf("create answer = %+v", created)
	}
	masked := created.Webhook.Credential
	if list, _ := send(http.MethodGet, "/webhooks", "", http.StatusOK); masked == "" || !strings.Contains(list, masked) || !strings.Contains(list, `"bearerSet":true`) {
		t.Fatalf("list = %s", list)
	}

	// What the form sends when only the callback URL was edited.
	_, updated := send(http.MethodPut, "/webhooks/partner", `{"callbackUrl":"https://93.184.216.34/new","credential":"`+masked+`","bearer":"","enabled":true,"clearBearer":false}`, http.StatusOK)
	row := helper.DBManager.DB.WebhookEndpoint.GetX(t.Context(), "partner")
	if row.Credential != credential || row.Bearer == nil || *row.Bearer != bearer || row.CallbackURL != "https://93.184.216.34/new" {
		t.Fatalf("stored endpoint = %+v", row)
	}
	if updated.Token != "" {
		t.Fatal("a save that kept the credential issued another token")
	}

	send(http.MethodPut, "/webhooks/partner", `{"credential":"abcd••••••••"}`, http.StatusBadRequest)
	if _, rotated := send(http.MethodPut, "/webhooks/partner", `{"credential":"new-credential"}`, http.StatusOK); rotated.Token == "" {
		t.Fatal("a new credential came without its token")
	}
	if _, cleared := send(http.MethodPut, "/webhooks/partner", `{"clearBearer":true}`, http.StatusOK); cleared.Webhook.BearerSet {
		t.Fatal("clearBearer kept the bearer")
	}
}

func TestAdminWebhookCRUDHandlersPreserveCallbackPlaceholders(t *testing.T) {
	helper := newAdminWebhookTestHelper(t)
	app := newAdminWebhookTestApp()
	app.Post("/webhooks", handleCreateAdminWebhook(helper))
	app.Put("/webhooks/:webhook_id", handleUpdateAdminWebhook(helper))

	createReq := httptest.NewRequest(http.MethodPost, "/webhooks", strings.NewReader(`{"id":"placeholder-test","credential":"cred-1","callbackUrl":"https://93.184.216.34/callback/{server}/{data_type}/{user_id}"}`))
	createReq.Header.Set("Content-Type", "application/json")
	createResp, err := app.Test(createReq)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if createResp.StatusCode != fiber.StatusOK {
		t.Fatalf("create status code = %d, want %d", createResp.StatusCode, fiber.StatusOK)
	}

	row, err := helper.DBManager.DB.WebhookEndpoint.Get(context.Background(), "placeholder-test")
	if err != nil {
		t.Fatalf("query created webhook endpoint returned error: %v", err)
	}
	if row.CallbackURL != "https://93.184.216.34/callback/{server}/{data_type}/{user_id}" {
		t.Fatalf("callback url = %q, want placeholders to be preserved", row.CallbackURL)
	}

	updateReq := httptest.NewRequest(http.MethodPut, "/webhooks/placeholder-test", strings.NewReader(`{"callbackUrl":"https://93.184.216.34/updated/{server}/{data_type}/{user_id}"}`))
	updateReq.Header.Set("Content-Type", "application/json")
	updateResp, err := app.Test(updateReq)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if updateResp.StatusCode != fiber.StatusOK {
		t.Fatalf("update status code = %d, want %d", updateResp.StatusCode, fiber.StatusOK)
	}

	row, err = helper.DBManager.DB.WebhookEndpoint.Get(context.Background(), "placeholder-test")
	if err != nil {
		t.Fatalf("query updated webhook endpoint returned error: %v", err)
	}
	if row.CallbackURL != "https://93.184.216.34/updated/{server}/{data_type}/{user_id}" {
		t.Fatalf("callback url = %q, want placeholders to be preserved after update", row.CallbackURL)
	}
}

// The stored bearer is never shown. Moving the endpoint to another origin with
// it would hand it to whoever runs the new address.
func TestAdminWebhookOriginChangeNeedsTheBearer(t *testing.T) {
	helper := newAdminWebhookTestHelper(t)
	app := newAdminWebhookTestApp()
	app.Put("/webhooks/:webhook_id", handleUpdateAdminWebhook(helper))
	db := helper.DBManager.DB
	for _, tc := range []struct {
		body   string
		status int
		bearer string
	}{
		{`{"callbackUrl":"https://8.8.8.8/callback"}`, 400, "stored"},
		{`{"callbackUrl":"https://8.8.8.8/callback","bearer":" "}`, 400, "stored"},
		{`{"callbackUrl":"https://93.184.216.34/other"}`, 200, "stored"},
		{`{"callbackUrl":"https://8.8.8.8/callback","bearer":"fresh"}`, 200, "fresh"},
		{`{"callbackUrl":"https://8.8.8.8/callback","clearBearer":true}`, 200, ""},
	} {
		db.WebhookEndpoint.Delete().ExecX(t.Context())
		db.WebhookEndpoint.Create().SetID("1").SetCredential("fixture").SetCallbackURL("https://93.184.216.34/callback").SetBearer("stored").SetEnabled(true).ExecX(t.Context())
		req := httptest.NewRequest(http.MethodPut, "/webhooks/1", strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		row := db.WebhookEndpoint.GetX(t.Context(), "1")
		bearer := ""
		if row.Bearer != nil {
			bearer = *row.Bearer
		}
		if resp.StatusCode != tc.status || bearer != tc.bearer {
			t.Errorf("%s: %d with bearer %q, want %d with %q", tc.body, resp.StatusCode, bearer, tc.status, tc.bearer)
		}
		if tc.status == 400 && (!strings.Contains(string(raw), "bearer must be entered again when the callback origin changes") || row.CallbackURL != "https://93.184.216.34/callback") {
			t.Errorf("%s: %s, callback %s", tc.body, raw, row.CallbackURL)
		}
	}
}

// A subscription names a game account. A plain admin sees all of them but those
// of super admins.
func TestAdminWebhookSubscribersForAPlainAdmin(t *testing.T) {
	helper := newAdminWebhookTestHelper(t)
	db := helper.DBManager.DB
	db.WebhookEndpoint.Create().SetID("1").SetCallbackURL("https://hooks.example.test/a").SetCredential("credential").ExecX(t.Context())
	for owner, role := range map[string]userSchema.Role{"u-1": userSchema.RoleUser, "s-1": userSchema.RoleSuperAdmin} {
		db.User.Create().SetID(owner).SetName(owner).SetEmail(owner + "@example.test").SetRole(role).ExecX(t.Context())
	}
	bind := func(owner, server, gameUserID string) {
		db.GameAccountBinding.Create().SetServer(server).SetGameUserID(gameUserID).SetVerified(true).SetUserID(owner).ExecX(t.Context())
	}
	bind("u-1", "jp", "101")
	bind("s-1", "jp", "102")
	bind("s-1", "en", "103") // the same number on another server is another account
	for _, gameUserID := range []string{"101", "102", "103", "104"} {
		if err := db.AddWebhookPushUser(t.Context(), gameUserID, "jp", "suite", "1"); err != nil {
			t.Fatal(err)
		}
	}
	for role, want := range map[string][]string{"admin": {"101", "103", "104"}, "super_admin": {"101", "102", "103", "104"}} {
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error {
			c.Locals("userID", "actor")
			c.Locals("userRole", role)
			return c.Next()
		})
		app.Get("/webhooks/:webhook_id/subscribers", handleListAdminWebhookSubscribers(helper))
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/webhooks/1/subscribers", nil))
		if err != nil {
			t.Fatal(err)
		}
		var page struct {
			Data adminWebhookSubscribersResponse `json:"updatedData"`
		}
		err = json.UnmarshalRead(resp.Body, &page)
		_ = resp.Body.Close()
		var got []string
		for _, item := range page.Data.Items {
			got = append(got, item.UserID)
		}
		slices.Sort(got)
		if err != nil || !slices.Equal(got, want) || page.Data.Total != len(want) {
			t.Errorf("%s sees %v of %d, %v; want %v", role, got, page.Data.Total, err, want)
		}
	}
}
