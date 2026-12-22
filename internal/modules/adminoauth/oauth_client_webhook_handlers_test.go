package adminoauth

import (
	"net/http"
	"testing"

	"github.com/gofiber/fiber/v3"
)

// The stored bearer is never shown. Moving the endpoint to another origin with
// it would hand it to whoever runs the new address.
func TestClientWebhookOriginChangeNeedsTheBearer(t *testing.T) {
	helper := newAdminOAuthTestHelper(t)
	db := helper.DBManager.DB
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "super-admin-1"); return c.Next() })
	app.Put("/oauth-clients/:client_id/webhooks/:webhook_id", handleUpdateHydraOAuthClientWebhook(helper))
	for _, tc := range []struct {
		stored, body string
		status       int
		bearer       string
	}{
		{"stored", `{"callbackUrl":"https://8.8.8.8/callback","enabled":true}`, 400, "stored"},
		{"stored", `{"callbackUrl":"https://93.184.216.34/other","enabled":true}`, 200, "stored"},
		{"stored", `{"enabled":false}`, 200, "stored"},
		{"stored", `{"callbackUrl":"https://8.8.8.8/callback","bearer":"fresh"}`, 200, "fresh"},
		{"stored", `{"callbackUrl":"https://8.8.8.8/callback","bearer":""}`, 200, ""},
		{"stored", `{"callbackUrl":"https://8.8.8.8/callback","clearBearer":true}`, 200, ""},
		{"", `{"callbackUrl":"https://8.8.8.8/callback"}`, 200, ""},
	} {
		db.OAuth2ClientWebhookEndpoint.Delete().ExecX(t.Context())
		create := db.OAuth2ClientWebhookEndpoint.Create().SetID("hook").SetClientID("bot-1").SetCallbackURL("https://93.184.216.34/callback").SetEnabled(true)
		if tc.stored != "" {
			create.SetBearer(tc.stored)
		}
		create.ExecX(t.Context())
		status, body := doAdminOAuthClientRequest(t, app, http.MethodPut, "/oauth-clients/bot-1/webhooks/hook", tc.body)
		row := db.OAuth2ClientWebhookEndpoint.GetX(t.Context(), "hook")
		bearer := ""
		if row.Bearer != nil {
			bearer = *row.Bearer
		}
		if status != tc.status || bearer != tc.bearer {
			t.Errorf("%s: %d with bearer %q, want %d with %q", tc.body, status, bearer, tc.status, tc.bearer)
		}
		if tc.status == 400 && (body.Message != "bearer must be entered again when the callback origin changes" || row.CallbackURL != "https://93.184.216.34/callback") {
			t.Errorf("%s: %q, callback %s", tc.body, body.Message, row.CallbackURL)
		}
	}
}
