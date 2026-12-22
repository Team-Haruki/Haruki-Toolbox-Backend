package adminwebhook

import (
	"strings"

	webhookModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/webhook"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
)

func buildAdminWebhookSettingsResponse(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) adminWebhookSettingsResponse {
	return adminWebhookSettingsResponse{
		Enabled:             apiHelper.GetWebhookEnabled(),
		JWTSecretConfigured: strings.TrimSpace(apiHelper.GetWebhookJWTSecret()) != "",
	}
}

const maskedCredentialSuffix = "••••••••"

// maskWebhookCredential keeps enough of a generated credential to tell two
// endpoints apart. A short one, typed by hand, is hidden completely.
func maskWebhookCredential(credential string) string {
	if runes := []rune(credential); len(runes) >= 16 {
		return string(runes[:4]) + maskedCredentialSuffix
	}
	return maskedCredentialSuffix
}

func buildAdminWebhookItem(row *postgresql.WebhookEndpoint) adminWebhookItem {
	item := adminWebhookItem{
		ID:                row.ID,
		Credential:        maskWebhookCredential(row.Credential),
		CallbackURL:       row.CallbackURL,
		Enabled:           row.Enabled,
		BearerSet:         row.Bearer != nil && strings.TrimSpace(*row.Bearer) != "",
		SubscriptionCount: len(row.Edges.Subscriptions),
	}
	createdAt := row.CreatedAt.UTC()
	item.CreatedAt = &createdAt
	return item
}

// buildAdminWebhookMutationResponse signs a token only for a new credential.
// The token does not expire, so it is not handed out again on every save.
func buildAdminWebhookMutationResponse(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, row *postgresql.WebhookEndpoint, newCredential bool) adminWebhookMutationResponse {
	resp := adminWebhookMutationResponse{
		Webhook:         buildAdminWebhookItem(row),
		TokenHeaderName: webhookModule.TokenHeaderName,
	}
	secret := strings.TrimSpace(apiHelper.GetWebhookJWTSecret())
	if secret == "" || !newCredential {
		return resp
	}
	token, err := webhookModule.SignWebhookToken(secret, row.ID, row.Credential)
	if err == nil {
		resp.Token = token
	}
	return resp
}
