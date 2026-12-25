package adminoauth

import (
	"context"

	"errors"
	"sort"
	"strings"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	platformPagination "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/pagination"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/oauth2clientwebhookendpoint"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

func handleListHydraOAuthClients(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		windowHours, err := parseAdminOAuthClientStatsWindowHours(c.Query("hours"))
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientList, adminAuditTargetTypeOAuthClient, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidHours, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid hours")
		}
		includeInactive, err := parseAdminOAuthClientIncludeInactive(c.Query("include_inactive"))
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientList, adminAuditTargetTypeOAuthClient, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidIncludeInactive, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid include_inactive")
		}
		page, pageSize, err := parseAdminOAuthClientListPagination(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientList, adminAuditTargetTypeOAuthClient, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidQueryFilters, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid pagination")
		}

		now := adminNowUTC()
		windowStart := now.Add(-time.Duration(windowHours) * time.Hour)
		hydraClients, err := oauth2Module.ListHydraOAuthClients(c.Context(), hydraConfig)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientList, adminAuditTargetTypeOAuthClient, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryClientsFailed, map[string]any{"hydraMode": true}))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query oauth clients")
		}

		clients := make([]oauth2Module.HydraOAuthClient, 0, len(hydraClients))
		for _, client := range hydraClients {
			if !includeInactive && !oauth2Module.HydraOAuthClientActive(&client) {
				continue
			}
			clients = append(clients, client)
		}
		sort.Slice(clients, func(i, j int) bool {
			left := hydraClientCreatedAt(&clients[i])
			right := hydraClientCreatedAt(&clients[j])
			if left.Equal(right) {
				return clients[i].ClientID > clients[j].ClientID
			}
			return left.After(right)
		})

		total := len(clients)
		offset := (page - 1) * pageSize
		if offset > total {
			offset = total
		}
		end := offset + pageSize
		if end > total {
			end = total
		}
		pageClients := clients[offset:end]
		items := make([]adminOAuthClientListItem, 0, len(pageClients))
		for _, client := range pageClients {
			grantTypes, deviceEnabled, devicePolicy := adminOAuthClientDeviceView(&client)
			items = append(items, adminOAuthClientListItem{
				ClientID:               client.ClientID,
				Name:                   strings.TrimSpace(client.ClientName),
				ClientType:             oauth2Module.HydraClientTypeFromAuthMethod(client.TokenEndpointAuthMethod),
				Active:                 oauth2Module.HydraOAuthClientActive(&client),
				CreatedAt:              hydraClientCreatedAt(&client),
				RedirectURIs:           append([]string{}, client.RedirectURIs...),
				PostLogoutRedirectURIs: append([]string{}, client.PostLogoutRedirectURIs...),
				Scopes:                 append([]string{}, oauth2Module.HydraOAuthClientScopes(&client)...),
				GrantTypes:             grantTypes,
				DeviceEnabled:          deviceEnabled,
				DevicePolicy:           devicePolicy,
				SkipConsent:            client.SkipConsent,
				SkipLogoutConsent:      client.SkipLogoutConsent,
				Usage:                  adminOAuthClientUsageStats{},
			})
		}
		resp := adminOAuthClientListResponse{
			GeneratedAt:     now,
			WindowHours:     windowHours,
			WindowStart:     windowStart,
			WindowEnd:       now,
			IncludeInactive: includeInactive,
			Page:            page,
			PageSize:        pageSize,
			Total:           total,
			TotalPages:      platformPagination.CalculateTotalPages(total, pageSize),
			HasMore:         platformPagination.HasMoreByOffset(page, pageSize, total),
			Items:           items,
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientList, adminAuditTargetTypeOAuthClient, "", harukiAPIHelper.SystemLogResultSuccess, map[string]any{
			"hydraMode":       true,
			"windowHours":     windowHours,
			"includeInactive": includeInactive,
			"total":           total,
		})
		return harukiAPIHelper.Responses.SuccessResponse(c, "success", &resp)
	}
}

func handleCreateHydraOAuthClient(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		_, _, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientCreate, adminAuditTargetTypeOAuthClient, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingUserSession, nil))
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		payload, err := parseAdminOAuthClientPayload(c, true)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientCreate, adminAuditTargetTypeOAuthClient, "", harukiAPIHelper.SystemLogResultFailure, adminOAuthClientPayloadFailureMetadata(err, nil))
			return respondAdminOAuthClientPayloadError(c, err)
		}
		warnings, err := validateAdminOAuthClientGrantRules(payload, effectiveAdminOAuthClientGrantTypes(payload, nil), effectiveAdminOAuthClientDevicePolicy(payload, nil))
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientCreate, adminAuditTargetTypeOAuthClient, payload.ClientID, harukiAPIHelper.SystemLogResultFailure, adminOAuthClientPayloadFailureMetadata(err, map[string]any{"hydraMode": true}))
			return respondAdminOAuthClientPayloadError(c, err)
		}
		for _, warning := range warnings {
			harukiLogger.Warnf("OAuth client %s: %s", payload.ClientID, warning)
		}
		plainSecret := ""
		if payload.ClientType == "confidential" {
			plainSecret, err = harukiOAuth2.GenerateRandomToken(32)
			if err != nil {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientCreate, adminAuditTargetTypeOAuthClient, payload.ClientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonCreateClientFailed, map[string]any{"hydraMode": true}))
				return harukiAPIHelper.ErrorInternal(c, err, "failed to create oauth client")
			}
		}
		unlock, err := hydraConfig.LockClientGrants(c.Context(), payload.ClientID, true)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to reserve oauth client")
		}
		defer unlock()
		if err := retireOrphanedClientWebhooks(c.Context(), apiHelper, hydraConfig, payload.ClientID); err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to clear previous oauth client webhooks")
		}
		createdClient, err := oauth2Module.CreateHydraOAuthClient(c.Context(), hydraConfig, oauth2Module.HydraOAuthClientUpsertInput{
			ClientID:               payload.ClientID,
			ClientSecret:           plainSecret,
			ClientName:             payload.Name,
			ClientType:             payload.ClientType,
			RedirectURIs:           payload.RedirectURIs,
			PostLogoutRedirectURIs: payload.PostLogoutRedirectURIs,
			Scopes:                 payload.Scopes,
			GrantTypes:             payload.GrantTypes,
			DevicePolicy:           payload.DevicePolicy.hydraDevicePolicy(),
			Active:                 true,
		})
		if err != nil {
			if oauth2Module.IsHydraConflictError(err) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientCreate, adminAuditTargetTypeOAuthClient, payload.ClientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonClientIdConflict, map[string]any{"hydraMode": true}))
				return harukiAPIHelper.ErrorBadRequest(c, "clientId already exists")
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientCreate, adminAuditTargetTypeOAuthClient, payload.ClientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonCreateClientFailed, map[string]any{"hydraMode": true}))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to create oauth client")
		}
		grantTypes, deviceEnabled, devicePolicy := adminOAuthClientDeviceView(createdClient)
		resp := adminOAuthClientCreateResponse{
			ClientID:               createdClient.ClientID,
			ClientSecret:           plainSecret,
			Name:                   strings.TrimSpace(createdClient.ClientName),
			ClientType:             oauth2Module.HydraClientTypeFromAuthMethod(createdClient.TokenEndpointAuthMethod),
			Active:                 oauth2Module.HydraOAuthClientActive(createdClient),
			RedirectURIs:           append([]string{}, createdClient.RedirectURIs...),
			PostLogoutRedirectURIs: append([]string{}, createdClient.PostLogoutRedirectURIs...),
			Scopes:                 append([]string{}, oauth2Module.HydraOAuthClientScopes(createdClient)...),
			GrantTypes:             grantTypes,
			DeviceEnabled:          deviceEnabled,
			DevicePolicy:           devicePolicy,
			CreatedAt:              hydraClientCreatedAt(createdClient),
		}
		auditMetadata := map[string]any{
			"hydraMode":             true,
			"clientType":            resp.ClientType,
			"scopeCount":            len(resp.Scopes),
			"redirectCnt":           len(resp.RedirectURIs),
			"postLogoutRedirectCnt": len(resp.PostLogoutRedirectURIs),
			"grantTypes":            resp.GrantTypes,
			"devicePolicy":          adminOAuthClientAuditDevicePolicy(resp.DevicePolicy),
		}
		if len(warnings) > 0 {
			auditMetadata["warnings"] = warnings
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientCreate, adminAuditTargetTypeOAuthClient, createdClient.ClientID, harukiAPIHelper.SystemLogResultSuccess, auditMetadata)
		return harukiAPIHelper.Responses.SuccessResponse(c, "oauth client created", &resp)
	}
}

func handleUpdateHydraOAuthClientActive(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		clientID := strings.TrimSpace(c.Params("client_id"))
		if clientID == "" {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientActiveUpdate, adminAuditTargetTypeOAuthClient, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingClientID, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "client_id is required")
		}
		actorUserID, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientActiveUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingUserSession, nil))
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		active, err := parseAdminOAuthClientActiveValue(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientActiveUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidRequestPayload, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid request payload")
		}
		unlock, err := hydraConfig.LockClientGrants(c.Context(), clientID, true)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to reserve oauth client update")
		}
		defer unlock()
		ctx, cancel := context.WithTimeout(c.Context(), hydraClientRevocationTimeout)
		defer cancel()
		updatedClient, err := oauth2Module.SetHydraOAuthClientActive(ctx, hydraConfig, clientID, active)
		if err != nil {
			if oauth2Module.IsHydraNotFoundError(err) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientActiveUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonClientNotFound, map[string]any{"hydraMode": true}))
				return harukiAPIHelper.ErrorNotFound(c, "client not found")
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientActiveUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonUpdateClientFailed, map[string]any{"hydraMode": true}))
			if errors.Is(err, harukiOAuth2.ErrGrantStoreNotConfigured) {
				return respondGrantStoreNotConfigured(c)
			}
			return harukiAPIHelper.ErrorInternal(c, err, "failed to update oauth client")
		}
		resp := adminOAuthClientActiveResponse{
			ClientID:           updatedClient.ClientID,
			Active:             oauth2Module.HydraOAuthClientActive(updatedClient),
			FailedSubjects:     []string{},
			RevocationComplete: true,
		}
		metadata := map[string]any{"hydraMode": true, "active": active}
		message := "oauth client status updated"
		if !active {
			// Disabling must cut existing access, not only flip the metadata flag. The
			// client is already disabled here, so revocation failures are reported in a
			// 200 and the admin can finish the job with revoke-all. The two calls that
			// cover all tokens at once come first: the sweep can take long or run out
			// of time. A grant store that does not answer must leave time for the steps
			// that only need Hydra.
			purgeCtx, cancelPurge := withHydraRevocationStep(ctx)
			purgeErr := hydraConfig.PurgeRefreshGrants(purgeCtx, clientID)
			cancelPurge()
			tokensErr := errors.Join(purgeErr, oauth2Module.DeleteHydraOAuthTokensByClientID(ctx, hydraConfig, clientID))
			if tokensErr != nil {
				harukiLogger.Warnf("Failed to delete tokens of disabled oauth client %s: %v", clientID, tokensErr)
				metadata["revokeTokensFailed"] = true
			}
			revocation, enumerateErr := revokeHydraClientGrantsPerSubject(ctx, apiHelper, hydraConfig, clientID, false)
			if enumerateErr != nil {
				harukiLogger.Warnf("Failed to list grants of disabled oauth client %s: %v", clientID, enumerateErr)
				metadata["queryAuthorizationsFailed"] = true
			}
			resp.RevokedSubjects = revocation.revoked
			resp.FailedSubjects = revocation.failedSubjectsVisibleTo(actorUserID, actorRole)
			resp.RevocationComplete = enumerateErr == nil && revocation.complete() && tokensErr == nil
			resp.RefreshGrantsPurged = purgeErr == nil
			metadata["revokedSubjects"] = revocation.revoked
			metadata["failedSubjects"] = len(revocation.failed)
			metadata["revocationComplete"] = resp.RevocationComplete
			metadata["refreshGrantsPurged"] = resp.RefreshGrantsPurged
			if !resp.RevocationComplete {
				message = "oauth client disabled, but some grants could not be revoked"
			}
		}
		writeRevocationAuditLog(c, apiHelper, adminAuditActionOAuthClientActiveUpdate, clientID, resp.RevocationComplete, metadata)
		return harukiAPIHelper.Responses.SuccessResponse(c, message, &resp)
	}
}

func handleUpdateHydraOAuthClient(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		clientID := strings.TrimSpace(c.Params("client_id"))
		if clientID == "" {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientUpdate, adminAuditTargetTypeOAuthClient, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingClientID, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "client_id is required")
		}
		_, _, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingUserSession, nil))
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		payload, err := parseAdminOAuthClientPayload(c, false)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminOAuthClientPayloadFailureMetadata(err, nil))
			return respondAdminOAuthClientPayloadError(c, err)
		}
		unlock, err := hydraConfig.LockClientGrants(c.Context(), clientID, true)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to reserve oauth client update")
		}
		defer unlock()
		currentClient, err := oauth2Module.GetHydraOAuthClient(c.Context(), hydraConfig, clientID)
		if err != nil {
			if oauth2Module.IsHydraNotFoundError(err) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonClientNotFound, map[string]any{"hydraMode": true}))
				return harukiAPIHelper.ErrorNotFound(c, "client not found")
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryClientFailed, map[string]any{"hydraMode": true}))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query oauth client")
		}
		if payload.PostLogoutRedirectURIs == nil {
			if err := ensureAdminOAuthClientKeptPostLogoutRedirectURIsMatch(currentClient.PostLogoutRedirectURIs, payload.RedirectURIs); err != nil {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminOAuthClientPayloadFailureMetadata(err, map[string]any{"hydraMode": true}))
				return respondAdminOAuthClientPayloadError(c, err)
			}
		}
		// Omitted grantTypes and devicePolicy keep the client's own, so the rules
		// are judged on those: a device-only client edited without grantTypes must
		// not be taken for an authorization code client missing redirect URIs.
		warnings, err := validateAdminOAuthClientGrantRules(payload, effectiveAdminOAuthClientGrantTypes(payload, currentClient), effectiveAdminOAuthClientDevicePolicy(payload, currentClient))
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminOAuthClientPayloadFailureMetadata(err, map[string]any{"hydraMode": true}))
			return respondAdminOAuthClientPayloadError(c, err)
		}
		for _, warning := range warnings {
			harukiLogger.Warnf("OAuth client %s: %s", clientID, warning)
		}
		plainSecret := ""
		if oauth2Module.HydraOAuthClientSwitchesToConfidential(currentClient, payload.ClientType) {
			// Hydra accepts the auth-method change without a secret and the client could then
			// never authenticate, so the secret goes into the same patch.
			plainSecret, err = harukiOAuth2.GenerateRandomToken(32)
			if err != nil {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonGenerateClientSecretFailed, map[string]any{"hydraMode": true}))
				return harukiAPIHelper.ErrorInternal(c, err, "failed to update oauth client")
			}
		}
		// Nil GrantTypes and DevicePolicy (omitted in the payload) keep the
		// registered grant_types, response_types and metadata.haruki.device.
		updatedClient, err := oauth2Module.UpdateHydraOAuthClient(c.Context(), hydraConfig, currentClient, oauth2Module.HydraOAuthClientUpsertInput{
			ClientID:               clientID,
			ClientSecret:           plainSecret,
			ClientName:             payload.Name,
			ClientType:             payload.ClientType,
			RedirectURIs:           payload.RedirectURIs,
			PostLogoutRedirectURIs: payload.PostLogoutRedirectURIs,
			Scopes:                 payload.Scopes,
			GrantTypes:             payload.GrantTypes,
			DevicePolicy:           payload.DevicePolicy.hydraDevicePolicy(),
		})
		if err != nil {
			if errors.Is(err, oauth2Module.ErrHydraPostLogoutRequiresRedirectURIs) {
				payloadErr := &adminOAuthClientPayloadError{Code: adminOAuthClientErrorCodePostLogoutRequiresRedirectURIs, Message: "postLogoutRedirectUris requires redirectUris"}
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminOAuthClientPayloadFailureMetadata(payloadErr, map[string]any{"hydraMode": true}))
				return respondAdminOAuthClientPayloadError(c, payloadErr)
			}
			// ErrHydraClientSecretRequired stays a 500: this handler generates the secret
			// whenever the switch needs one, so that error means a bug, not bad input.
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonUpdateClientFailed, map[string]any{"hydraMode": true}))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to update oauth client")
		}
		grantTypes, deviceEnabled, devicePolicy := adminOAuthClientDeviceView(updatedClient)
		resp := adminOAuthClientUpdateResponse{
			ClientID:               updatedClient.ClientID,
			ClientSecret:           plainSecret,
			Name:                   strings.TrimSpace(updatedClient.ClientName),
			ClientType:             oauth2Module.HydraClientTypeFromAuthMethod(updatedClient.TokenEndpointAuthMethod),
			Active:                 oauth2Module.HydraOAuthClientActive(updatedClient),
			RedirectURIs:           append([]string{}, updatedClient.RedirectURIs...),
			PostLogoutRedirectURIs: append([]string{}, updatedClient.PostLogoutRedirectURIs...),
			Scopes:                 append([]string{}, oauth2Module.HydraOAuthClientScopes(updatedClient)...),
			GrantTypes:             grantTypes,
			DeviceEnabled:          deviceEnabled,
			DevicePolicy:           devicePolicy,
			CreatedAt:              hydraClientCreatedAt(updatedClient),
		}
		auditMetadata := map[string]any{
			"hydraMode":             true,
			"clientType":            resp.ClientType,
			"scopeCount":            len(resp.Scopes),
			"redirectCnt":           len(resp.RedirectURIs),
			"postLogoutRedirectCnt": len(resp.PostLogoutRedirectURIs),
			"clientSecretIssued":    plainSecret != "",
			"grantTypes":            resp.GrantTypes,
			"devicePolicy":          adminOAuthClientAuditDevicePolicy(resp.DevicePolicy),
		}
		if len(warnings) > 0 {
			auditMetadata["warnings"] = warnings
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientUpdate, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultSuccess, auditMetadata)
		return harukiAPIHelper.Responses.SuccessResponse(c, "oauth client updated", &resp)
	}
}

func handleRotateHydraOAuthClientSecret(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		clientID := strings.TrimSpace(c.Params("client_id"))
		if clientID == "" {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRotateSecret, adminAuditTargetTypeOAuthClient, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingClientID, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "client_id is required")
		}
		_, _, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRotateSecret, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingUserSession, nil))
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		plainSecret, err := harukiOAuth2.GenerateRandomToken(32)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRotateSecret, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonGenerateClientSecretFailed, map[string]any{"hydraMode": true}))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to rotate oauth client secret")
		}
		unlock, err := hydraConfig.LockClientGrants(c.Context(), clientID, true)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to reserve oauth client update")
		}
		defer unlock()
		if _, err := oauth2Module.RotateHydraOAuthClientSecret(c.Context(), hydraConfig, clientID, plainSecret); err != nil {
			if oauth2Module.IsHydraNotFoundError(err) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRotateSecret, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonClientNotFound, map[string]any{"hydraMode": true}))
				return harukiAPIHelper.ErrorNotFound(c, "client not found")
			}
			if errors.Is(err, oauth2Module.ErrHydraPublicClientHasNoSecret) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRotateSecret, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonPublicClientHasNoSecret, map[string]any{"hydraMode": true}))
				return harukiAPIHelper.Responses.UpdatedDataResponse(c, fiber.StatusBadRequest, "public clients have no secret to rotate", &adminOAuthClientErrorData{Code: adminOAuthClientErrorCodePublicClientHasNoSecret})
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRotateSecret, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonUpdateClientSecretFailed, map[string]any{"hydraMode": true}))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to rotate oauth client secret")
		}
		resp := adminOAuthClientRotateSecretResponse{ClientID: clientID, ClientSecret: plainSecret}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRotateSecret, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultSuccess, map[string]any{"hydraMode": true})
		return harukiAPIHelper.Responses.SuccessResponse(c, "oauth client secret rotated", &resp)
	}
}

func handleDeleteHydraOAuthClient(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		clientID := strings.TrimSpace(c.Params("client_id"))
		if clientID == "" {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientDelete, adminAuditTargetTypeOAuthClient, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingClientID, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "client_id is required")
		}
		_, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientDelete, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingUserSession, nil))
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		options, err := parseAdminOAuthClientDeleteOptions(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientDelete, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidRequestPayload, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid request payload")
		}
		unlock, err := hydraConfig.LockClientGrants(c.Context(), clientID, true)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to reserve oauth client")
		}
		defer unlock()
		if _, err := oauth2Module.GetHydraOAuthClient(c.Context(), hydraConfig, clientID); err != nil {
			if oauth2Module.IsHydraNotFoundError(err) {
				if err := deleteOAuth2ClientWebhooks(c.Context(), apiHelper, clientID); err != nil {
					adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientDelete, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, map[string]any{"reason": "delete_webhooks_failed"})
					return harukiAPIHelper.ErrorInternal(c, err, "oauth client deleted but webhook cleanup failed")
				}
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientDelete, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonClientNotFound, map[string]any{"hydraMode": true}))
				return harukiAPIHelper.ErrorNotFound(c, "client not found")
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientDelete, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryClientFailed, map[string]any{"hydraMode": true}))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query oauth client")
		}
		deletedAuthorizations := 0
		if options.DeleteAuthorizations {
			// Nothing to revoke first: deleting the client cascades to its consent
			// sessions and tokens in Hydra. The grants are only counted.
			if records, listErr := collectHydraClientAuthorizationRecords(c.Context(), apiHelper, hydraConfig, clientID, actorRole); listErr == nil {
				deletedAuthorizations = len(records)
			}
		}
		deletedTokens := 0
		if options.DeleteTokens {
			if err := oauth2Module.DeleteHydraOAuthTokensByClientID(c.Context(), hydraConfig, clientID); err != nil {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientDelete, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonDeleteTokensFailed, map[string]any{"hydraMode": true}))
				return harukiAPIHelper.ErrorInternal(c, err, "failed to delete oauth tokens")
			}
		}
		if err := oauth2Module.DeleteHydraOAuthClient(c.Context(), hydraConfig, clientID); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientDelete, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonDeleteClientFailed, map[string]any{"hydraMode": true}))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to delete oauth client")
		}
		if err := deleteOAuth2ClientWebhooks(c.Context(), apiHelper, clientID); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientDelete, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, map[string]any{"reason": "delete_webhooks_failed"})
			return harukiAPIHelper.ErrorInternal(c, err, "oauth client deleted but webhook cleanup failed")
		}
		resp := adminOAuthClientDeleteResponse{
			ClientID:              clientID,
			DeleteAuthorizations:  options.DeleteAuthorizations,
			DeleteTokens:          options.DeleteTokens,
			DeletedAuthorizations: deletedAuthorizations,
			DeletedTokens:         deletedTokens,
			RevokeAuthorizations:  options.DeleteAuthorizations,
			RevokeTokens:          options.DeleteTokens,
			RevokedAuthorizations: deletedAuthorizations,
			RevokedTokens:         deletedTokens,
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientDelete, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultSuccess, map[string]any{"hydraMode": true, "deleteAuthorizations": options.DeleteAuthorizations, "deleteTokens": options.DeleteTokens, "deletedAuthorizations": deletedAuthorizations, "deletedTokens": deletedTokens})
		return harukiAPIHelper.Responses.SuccessResponse(c, "oauth client deleted", &resp)
	}
}

// A failed deletion cleanup may leave local callbacks behind. Before creating
// a client with that ID, require confirmed absence in Hydra and remove them.
func retireOrphanedClientWebhooks(ctx context.Context, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydra *harukiOAuth2.HydraConfig, clientID string) error {
	if helper.DBManager == nil || helper.DBManager.DB == nil {
		return errors.New("oauth client webhook storage unavailable")
	}
	exists, err := helper.DBManager.DB.OAuth2ClientWebhookEndpoint.Query().Where(oauth2clientwebhookendpoint.ClientIDEQ(clientID)).Exist(ctx)
	if err != nil || !exists {
		return err
	}
	_, err = oauth2Module.GetHydraOAuthClient(ctx, hydra, clientID)
	if oauth2Module.IsHydraNotFoundError(err) {
		return deleteOAuth2ClientWebhooks(ctx, helper, clientID)
	}
	return err
}

func deleteOAuth2ClientWebhooks(ctx context.Context, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, clientID string) error {
	if helper.DBManager == nil || helper.DBManager.DB == nil {
		return errors.New("oauth client webhook storage unavailable")
	}
	_, err := helper.DBManager.DB.OAuth2ClientWebhookEndpoint.Delete().Where(oauth2clientwebhookendpoint.ClientIDEQ(clientID)).Exec(ctx)
	return err
}
