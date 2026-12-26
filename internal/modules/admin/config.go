package admin

import (
	"context"
	"strings"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/gofiber/fiber/v3"
)

type publicAPIKeysPayload struct {
	AllowedKeys []string `json:"publicApiAllowedKeys"`
}

type publicAPIKeysResponse struct {
	AllowedKeys []string `json:"publicApiAllowedKeys"`
}

type runtimeConfigPayload struct {
	AllowedKeys         *([]string) `json:"publicApiAllowedKeys,omitzero"`
	PrivateAPIToken     *string     `json:"privateApiToken,omitzero"`
	PrivateAPIUserAgent *string     `json:"privateApiUserAgent,omitzero"`
	WebhookEnabled      *bool       `json:"webhookEnabled,omitzero"`
	// OAuth2DeviceFlowEnabled is the device-flow runtime switch; omitted keeps it.
	OAuth2DeviceFlowEnabled *bool `json:"oauth2DeviceFlowEnabled,omitzero"`
	// DiagnosticsEnabled opens or closes the diagnostics listener; omitted keeps it.
	DiagnosticsEnabled *bool `json:"diagnosticsEnabled,omitzero"`
	connectionsPayload
}

type runtimeConfigResponse struct {
	AllowedKeys []string `json:"publicApiAllowedKeys"`

	PrivateAPITokenConfigured bool   `json:"privateApiTokenConfigured"`
	PrivateAPIUserAgent       string `json:"privateApiUserAgent"`
	WebhookEnabled            bool   `json:"webhookEnabled"`
	// OAuth2DeviceFlowEnabled is the effective switch: a missing field is false.
	OAuth2DeviceFlowEnabled bool `json:"oauth2DeviceFlowEnabled"`
	// DiagnosticsEnabled is the switch as well, not whether the listener is open.
	DiagnosticsEnabled bool `json:"diagnosticsEnabled"`
	// ConnectionsMode is off, trial or on; a missing or unknown value is off.
	ConnectionsMode         string     `json:"connectionsMode"`
	ConnectionsTrialUserIDs []string   `json:"connectionsTrialUserIds"`
	LegacyGrantsEndAt       *time.Time `json:"legacyGrantsEndAt"`
}

func sanitizePublicAPIAllowedKeys(keys []string) ([]string, error) {
	result := make([]string, 0, len(keys))
	seen := make(map[string]struct{}, len(keys))

	for _, key := range keys {
		normalizedKey := strings.TrimSpace(key)
		if normalizedKey == "" {
			return nil, fiber.NewError(fiber.StatusBadRequest, "publicApiAllowedKeys contains empty value")
		}
		if _, ok := seen[normalizedKey]; ok {
			continue
		}
		seen[normalizedKey] = struct{}{}
		result = append(result, normalizedKey)
	}

	return result, nil
}

func sanitizeOptionalRuntimeSecret(raw *string, fieldName string) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" {
		return nil, fiber.NewError(fiber.StatusBadRequest, fieldName+" cannot be empty")
	}
	if config.IsExampleCredential(trimmed) {
		return nil, fiber.NewError(fiber.StatusBadRequest, fieldName+" cannot be an example credential")
	}
	out := trimmed
	return &out, nil
}

func buildRuntimeConfigResponse(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) runtimeConfigResponse {
	privateAPIToken, privateAPIUserAgent := apiHelper.GetPrivateAPIAuth()
	// On an error this is the last known snapshot, as for the values above.
	snapshot, _ := apiHelper.CurrentRuntimeConfig(ctx)

	connections := snapshot.ConnectionSettings()
	return runtimeConfigResponse{
		ConnectionsMode:         connections.Mode,
		ConnectionsTrialUserIDs: append([]string{}, connections.TrialUserIDs...),
		LegacyGrantsEndAt:       connections.LegacyGrantsEndAt,

		AllowedKeys: append([]string(nil), apiHelper.GetAllowedKeys()...),

		PrivateAPITokenConfigured: strings.TrimSpace(privateAPIToken) != "",
		PrivateAPIUserAgent:       strings.TrimSpace(privateAPIUserAgent),
		WebhookEnabled:            apiHelper.GetWebhookEnabled(),
		OAuth2DeviceFlowEnabled:   apiHelper.GetOAuth2DeviceFlowEnabled(),
		DiagnosticsEnabled:        snapshot.DiagnosticsSwitchOn(),
	}
}

func clearPublicAccessCache(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, c fiber.Ctx) error {
	if apiHelper == nil || apiHelper.DBManager == nil || apiHelper.DBManager.Redis == nil {
		return nil
	}
	return apiHelper.DBManager.Redis.ClearNamespace(c.Context(), harukiRedis.GameDataNamespace())
}

// handlePurgeGameDataCache empties the game-data response cache.
//
// It exists as its own endpoint because the cutover REQUIRES it: flipping
// game_data.read_source changes which datastore builds a response body, but no
// cache key records which one produced the body it holds. Without a purge in the
// same step, a stamp minted against one store answers 304 for a body built by
// the other, and the mismatch persists until each entry expires.
//
// Before this existed the only way to trigger it was as a side effect of PUTting
// the key allowlist back unchanged — a trick that works until someone
// reorganises that handler.
func handlePurgeGameDataCache(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		if err := clearPublicAccessCache(apiHelper, c); err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to purge game data cache")
		}
		return c.JSON(fiber.Map{"purged": true})
	}
}

func handleGetPublicAPIAllowedKeys(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		keys := apiHelper.GetAllowedKeys()
		resp := publicAPIKeysResponse{AllowedKeys: keys}
		return harukiAPIHelper.Responses.SuccessResponse(c, "success", &resp)
	}
}

func handleUpdatePublicAPIAllowedKeys(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		var payload publicAPIKeysPayload
		if err := c.Bind().Body(&payload); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigPublicAPIKeysUpdate, adminAuditTargetTypeConfig, "public_api_allowed_keys", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidRequestPayload, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request payload")
		}

		sanitizedKeys, err := sanitizePublicAPIAllowedKeys(payload.AllowedKeys)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigPublicAPIKeysUpdate, adminAuditTargetTypeConfig, "public_api_allowed_keys", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidPublicApiKeys, nil))
			return respondFiberOrBadRequest(c, err, "invalid public api keys")
		}

		if err := clearPublicAccessCache(apiHelper, c); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigPublicAPIKeysUpdate, adminAuditTargetTypeConfig, "public_api_allowed_keys", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonClearPublicCacheFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to clear public api cache")
		}
		if err := apiHelper.UpdateRuntimeConfig(harukiAPIHelper.RuntimeConfigUpdate{
			AllowedKeys: &sanitizedKeys,
		}); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigPublicAPIKeysUpdate, adminAuditTargetTypeConfig, "public_api_allowed_keys", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonPersistRuntimeConfigFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to persist runtime config")
		}

		resp := publicAPIKeysResponse{AllowedKeys: sanitizedKeys}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigPublicAPIKeysUpdate, adminAuditTargetTypeConfig, "public_api_allowed_keys", harukiAPIHelper.SystemLogResultSuccess, map[string]any{
			"keyCount": len(sanitizedKeys),
		})
		return harukiAPIHelper.Responses.SuccessResponse(c, "public api keys updated", &resp)
	}
}

func handleGetRuntimeConfig(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		resp := buildRuntimeConfigResponse(c.Context(), apiHelper)
		return harukiAPIHelper.Responses.SuccessResponse(c, "success", &resp)
	}
}

func handleUpdateRuntimeConfig(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		var payload runtimeConfigPayload
		if err := c.Bind().Body(&payload); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigRuntimeUpdate, adminAuditTargetTypeConfig, "runtime", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidRequestPayload, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request payload")
		}

		update := harukiAPIHelper.RuntimeConfigUpdate{}
		if payload.AllowedKeys != nil {
			sanitizedKeys, err := sanitizePublicAPIAllowedKeys(*payload.AllowedKeys)
			if err != nil {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigRuntimeUpdate, adminAuditTargetTypeConfig, "runtime", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidPublicApiKeys, nil))
				return respondFiberOrBadRequest(c, err, "invalid public api keys")
			}
			update.AllowedKeys = &sanitizedKeys
		}

		privateAPIToken, err := sanitizeOptionalRuntimeSecret(payload.PrivateAPIToken, "privateApiToken")
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigRuntimeUpdate, adminAuditTargetTypeConfig, "runtime", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidPrivateApiToken, nil))
			return respondFiberOrBadRequest(c, err, "invalid privateApiToken")
		}

		if privateAPIToken != nil {
			update.PrivateAPIToken = privateAPIToken
		}
		if payload.PrivateAPIUserAgent != nil {
			privateAPIUserAgent := strings.TrimSpace(*payload.PrivateAPIUserAgent)
			update.PrivateAPIUserAgent = &privateAPIUserAgent
		}
		if payload.WebhookEnabled != nil {
			update.WebhookEnabled = payload.WebhookEnabled
		}
		if payload.OAuth2DeviceFlowEnabled != nil {
			update.OAuth2DeviceFlowEnabled = payload.OAuth2DeviceFlowEnabled
		}
		update.DiagnosticsEnabled = payload.DiagnosticsEnabled
		if err := payload.connectionsPayload.apply(&update); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigRuntimeUpdate, adminAuditTargetTypeConfig, "runtime", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidRequestPayload, nil))
			return respondFiberOrBadRequest(c, err, "invalid connections settings")
		}
		if dormant, err := dormantGrants(c.Context(), apiHelper, update); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigRuntimeUpdate, adminAuditTargetTypeConfig, "runtime", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata("count_dormant_grants_failed", nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to check the earlier grants")
		} else if dormant > 0 {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigRuntimeUpdate, adminAuditTargetTypeConfig, "runtime", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata("dormant_grants", map[string]any{"count": dormant}))
			return harukiAPIHelper.Responses.UpdatedDataResponse(c, fiber.StatusConflict, "earlier grants that open nothing now would work again; delete them first",
				&dormantGrantsRefusal{Code: "dormant_grants", Count: dormant})
		}

		if update.AllowedKeys != nil {
			if err := clearPublicAccessCache(apiHelper, c); err != nil {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigRuntimeUpdate, adminAuditTargetTypeConfig, "runtime", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonClearPublicCacheFailed, nil))
				return harukiAPIHelper.ErrorInternal(c, err, "failed to clear public api cache")
			}
		}
		if err := apiHelper.UpdateRuntimeConfig(update); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigRuntimeUpdate, adminAuditTargetTypeConfig, "runtime", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonPersistRuntimeConfigFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to persist runtime config")
		}

		resp := buildRuntimeConfigResponse(c.Context(), apiHelper)
		auditMetadata := map[string]any{
			"updatedPublicAPIKeys": payload.AllowedKeys != nil,
			"updatedPrivateToken":  privateAPIToken != nil,
			"updatedWebhookFlag":   payload.WebhookEnabled != nil,
		}
		if payload.OAuth2DeviceFlowEnabled != nil {
			// The new value, so an incident review sees who switched it and how.
			auditMetadata["oauth2DeviceFlowEnabled"] = *payload.OAuth2DeviceFlowEnabled
		}
		if payload.DiagnosticsEnabled != nil {
			auditMetadata["diagnosticsEnabled"] = *payload.DiagnosticsEnabled
		}
		if update.ConnectionsMode != nil {
			auditMetadata["connectionsMode"] = *update.ConnectionsMode
		}
		if update.ConnectionsTrialUserIDs != nil {
			auditMetadata["connectionsTrialUsers"] = len(*update.ConnectionsTrialUserIDs)
		}
		if update.LegacyGrantsEndAt != nil {
			auditMetadata["legacyGrantsEndAt"] = *update.LegacyGrantsEndAt
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionConfigRuntimeUpdate, adminAuditTargetTypeConfig, "runtime", harukiAPIHelper.SystemLogResultSuccess, auditMetadata)
		return harukiAPIHelper.Responses.SuccessResponse(c, "runtime config updated", &resp)
	}
}
