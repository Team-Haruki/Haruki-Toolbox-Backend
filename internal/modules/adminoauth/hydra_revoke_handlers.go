package adminoauth

import (
	"errors"
	"fmt"
	"strings"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
)

// respondGrantStoreNotConfigured refuses an action that has to delete refresh
// grants first. Trying again does not help, only the operator's setting does.
func respondGrantStoreNotConfigured(c fiber.Ctx) error {
	return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusServiceUnavailable, "oauth grant store is not configured", nil)
}

func handleRevokeHydraOAuthClient(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		clientID := strings.TrimSpace(c.Params("client_id"))
		if clientID == "" {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingClientID, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "client_id is required")
		}
		actorUserID, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingUserSession, nil))
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		options, err := parseAdminOAuthClientRevokeOptions(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidRequestPayload, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid request payload")
		}
		if !options.RevokeAuthorizations && !options.RevokeTokens {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonNothingToRevoke, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "at least one revoke option must be true")
		}
		if _, err := oauth2Module.GetHydraOAuthClient(c.Context(), hydraConfig, clientID); err != nil {
			if oauth2Module.IsHydraNotFoundError(err) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonClientNotFound, map[string]any{"hydraMode": true}))
				return harukiAPIHelper.ErrorNotFound(c, "client not found")
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryClientFailed, map[string]any{"hydraMode": true}))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query oauth client")
		}
		var targetUser *postgresql.User
		if options.TargetUserID != "" {
			targetUser, err = apiHelper.DBManager.DB.User.Query().Where(userSchema.IDEQ(options.TargetUserID)).Select(userSchema.FieldID, userSchema.FieldRole, userSchema.FieldKratosIdentityID).Only(c.Context())
			if err != nil {
				if postgresql.IsNotFound(err) {
					adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonTargetUserNotFound, map[string]any{"targetUserID": options.TargetUserID, "hydraMode": true}))
					return harukiAPIHelper.ErrorNotFound(c, "target user not found")
				}
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryTargetUserFailed, map[string]any{"hydraMode": true}))
				return harukiAPIHelper.ErrorInternal(c, err, "failed to query target user")
			}
			if err := adminCoreModule.EnsureAdminCanManageTargetUser(actorUserID, actorRole, targetUser.ID, string(targetUser.Role)); err != nil {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonPermissionDenied, map[string]any{
					"targetUserID": targetUser.ID,
					"actorRole":    actorRole,
					"targetRole":   adminCoreModule.NormalizeRole(string(targetUser.Role)),
					"hydraMode":    true,
				}))
				return adminCoreModule.RespondFiberOrForbidden(c, err, "insufficient permissions")
			}
		}
		if targetUser != nil && options.RevokeTokens {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonRevokeTokensFailed, map[string]any{"hydraMode": true, "targetUserID": targetUser.ID}))
			return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusNotImplemented, "targeted token revocation is unavailable while oauth2 is backed by hydra", nil)
		}
		unlock, lockErr := hydraConfig.LockClientGrants(c.Context(), clientID, true)
		if lockErr != nil {
			return harukiAPIHelper.ErrorInternal(c, lockErr, "failed to reserve oauth revocation")
		}
		defer unlock()
		if targetUser == nil {
			if err := hydraConfig.PurgeRefreshGrants(c.Context(), clientID); err != nil {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonRevokeTokensFailed, map[string]any{"hydraMode": true}))
				if errors.Is(err, harukiOAuth2.ErrGrantStoreNotConfigured) {
					return respondGrantStoreNotConfigured(c)
				}
				return harukiAPIHelper.ErrorInternal(c, err, "failed to revoke refresh grants")
			}
		}
		revokedAuthorizations := 0
		revokedSubjects := 0
		failedSubjects := []string{}
		failedSubjectCount := 0
		if options.RevokeAuthorizations {
			if targetUser != nil {
				subjects := oauth2Module.HydraSubjectsForUser(targetUser.ID, targetUser.KratosIdentityID)
				if sessions, listErr := oauth2Module.ListHydraConsentSessionsForSubjects(c.Context(), hydraConfig, subjects); listErr == nil {
					for _, session := range sessions {
						if session.ConsentRequest.Client.ClientID == clientID {
							revokedAuthorizations++
						}
					}
				}
				revoked, _, err := oauth2Module.RevokeHydraConsentSessionsForSubjects(c.Context(), hydraConfig, clientID, subjects)
				if err != nil {
					adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonRevokeAuthorizationsFailed, map[string]any{"hydraMode": true}))
					return harukiAPIHelper.ErrorInternal(c, err, "failed to revoke oauth authorizations")
				}
				revokedSubjects = revoked
			} else {
				revocation, err := revokeHydraClientGrantsPerSubject(c.Context(), apiHelper, hydraConfig, clientID)
				if err != nil {
					adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryAuthorizationsFailed, map[string]any{"hydraMode": true}))
					return harukiAPIHelper.ErrorInternal(c, err, "failed to revoke oauth authorizations")
				}
				// Grants were found but not one is confirmed revoked: every holder has a
				// failed subject. That is a failure, not a partial success. revocation.revoked
				// cannot decide this, because it also counts a holder's empty second subject.
				// Revoking is idempotent, so the admin can simply retry.
				if !revocation.complete() && (revocation.revoked == 0 || len(revocation.records) > 0 && revocation.revokedAuthorizations() == 0) {
					adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonRevokeAuthorizationsFailed, map[string]any{"hydraMode": true, "revokedSubjects": revocation.revoked, "failedSubjects": len(revocation.failed)}))
					return harukiAPIHelper.ErrorInternal(c, fmt.Errorf("no grant is confirmed revoked, %d subjects failed", len(revocation.failed)), "failed to revoke oauth authorizations")
				}
				revokedAuthorizations = revocation.revokedAuthorizations()
				revokedSubjects = revocation.revoked
				failedSubjects = revocation.failedSubjectsVisibleTo(actorUserID, actorRole)
				failedSubjectCount = len(revocation.failed)
			}
		}
		revokedTokens := 0
		if targetUser == nil && options.RevokeTokens {
			// Access tokens only: refresh tokens die with the consent sessions revoked above.
			if err := oauth2Module.DeleteHydraOAuthTokensByClientID(c.Context(), hydraConfig, clientID); err != nil {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonRevokeTokensFailed, map[string]any{"hydraMode": true, "revokedSubjects": revokedSubjects, "failedSubjects": failedSubjectCount}))
				return harukiAPIHelper.ErrorInternal(c, err, "failed to revoke oauth tokens")
			}
		}
		var targetUserID *string
		if targetUser != nil {
			target := targetUser.ID
			targetUserID = &target
		}
		resp := adminOAuthClientRevokeResponse{
			ClientID:              clientID,
			TargetUserID:          targetUserID,
			RevokeAuthorizations:  options.RevokeAuthorizations,
			RevokeTokens:          options.RevokeTokens && targetUser == nil,
			RevokedAuthorizations: revokedAuthorizations,
			RevokedTokens:         revokedTokens,
			RevokedSubjects:       revokedSubjects,
			FailedSubjects:        failedSubjects,
			RevocationComplete:    failedSubjectCount == 0,
		}
		metadata := map[string]any{
			"hydraMode":             true,
			"revokeAuthorizations":  options.RevokeAuthorizations,
			"revokeTokens":          options.RevokeTokens && targetUser == nil,
			"revokedAuthorizations": revokedAuthorizations,
			"revokedTokens":         revokedTokens,
			"revokedSubjects":       revokedSubjects,
			"failedSubjects":        failedSubjectCount,
			"revocationComplete":    resp.RevocationComplete,
		}
		if targetUser != nil {
			metadata["targetUserID"] = targetUser.ID
		}
		message := "oauth client authorizations revoked"
		if !resp.RevocationComplete {
			message = "oauth client authorizations revoked partially"
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRevoke, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultSuccess, metadata)
		return harukiAPIHelper.Responses.SuccessResponse(c, message, &resp)
	}
}

func handleRestoreHydraOAuthClient(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		clientID := strings.TrimSpace(c.Params("client_id"))
		if clientID == "" {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRestore, adminAuditTargetTypeOAuthClient, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingClientID, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "client_id is required")
		}
		_, _, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRestore, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingUserSession, nil))
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		unlock, err := hydraConfig.LockClientGrants(c.Context(), clientID, true)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to reserve oauth client")
		}
		defer unlock()
		updatedClient, err := oauth2Module.SetHydraOAuthClientActive(c.Context(), hydraConfig, clientID, true)
		if err != nil {
			if oauth2Module.IsHydraNotFoundError(err) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRestore, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonClientNotFound, map[string]any{"hydraMode": true}))
				return harukiAPIHelper.ErrorNotFound(c, "client not found")
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRestore, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonRestoreClientFailed, map[string]any{"hydraMode": true}))
			if errors.Is(err, harukiOAuth2.ErrGrantStoreNotConfigured) {
				return respondGrantStoreNotConfigured(c)
			}
			return harukiAPIHelper.ErrorInternal(c, err, "failed to restore oauth client")
		}
		resp := adminOAuthClientRestoreResponse{ClientID: updatedClient.ClientID, Active: oauth2Module.HydraOAuthClientActive(updatedClient)}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionOAuthClientRestore, adminAuditTargetTypeOAuthClient, clientID, harukiAPIHelper.SystemLogResultSuccess, map[string]any{"hydraMode": true})
		return harukiAPIHelper.Responses.SuccessResponse(c, "oauth client restored", &resp)
	}
}
