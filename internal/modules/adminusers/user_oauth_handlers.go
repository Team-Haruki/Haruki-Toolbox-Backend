package adminusers

import (
	"hash/fnv"
	"strings"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
)

func handleListUserOAuthAuthorizations(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		targetUserID := strings.TrimSpace(c.Params("target_user_id"))
		if targetUserID == "" {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthList, adminAuditTargetTypeUser, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingTargetUserID, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "target_user_id is required")
		}
		actorUserID, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthList, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingUserSession, nil))
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		targetUser, err := visibleAdminTargetUsers(apiHelper.DBManager.DB.User.Query(), actorRole).Where(userSchema.IDEQ(targetUserID)).Select(userSchema.FieldID, userSchema.FieldRole, userSchema.FieldKratosIdentityID, userSchema.FieldName, userSchema.FieldEmail, userSchema.FieldBanned).Only(c.Context())
		if err != nil {
			if postgresql.IsNotFound(err) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthList, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonTargetUserNotFound, nil))
				return harukiAPIHelper.ErrorNotFound(c, "user not found")
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthList, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryTargetUserFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query target user")
		}
		if err := adminCoreModule.EnsureAdminCanViewTargetUser(actorUserID, actorRole, targetUser.ID, string(targetUser.Role)); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthList, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonPermissionDenied, map[string]any{"actorRole": actorRole, "targetRole": adminCoreModule.NormalizeRole(string(targetUser.Role))}))
			return adminCoreModule.RespondFiberOrForbidden(c, err, "insufficient permissions")
		}
		includeRevoked, err := parseAdminOAuthIncludeRevoked(c.Query("include_revoked"))
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthList, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidQueryFilters, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid include_revoked filter")
		}
		if includeRevoked {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthList, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidQueryFilters, map[string]any{"hydraMode": true}))
			return harukiAPIHelper.ErrorBadRequest(c, "include_revoked is not supported in hydra mode")
		}
		hydraSubjects := oauth2Module.HydraSubjectsForUser(targetUser.ID, targetUser.KratosIdentityID)
		sessions, err := oauth2Module.ListHydraConsentSessionsForSubjects(c.Context(), hydraConfig, hydraSubjects)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthList, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryAuthorizationsFailed, map[string]any{"hydraMode": true}))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query oauth authorizations")
		}
		items := make([]adminOAuthAuthorizationListItem, 0, len(sessions))
		for _, session := range sessions {
			createdAt := adminNowUTC()
			if session.HandledAt != nil {
				createdAt = session.HandledAt.UTC()
			}
			items = append(items, adminOAuthAuthorizationListItem{
				AuthorizationID:  stableHydraAuthorizationID(session.ConsentRequestID, session.ConsentRequest.Client.ClientID),
				ConsentRequestID: session.ConsentRequestID,
				ClientID:         session.ConsentRequest.Client.ClientID,
				ClientName:       session.ConsentRequest.Client.ClientName,
				ClientType:       oauth2Module.HydraClientTypeFromAuthMethod(session.ConsentRequest.Client.TokenEndpointAuthMethod),
				ClientActive:     true,
				Scopes:           append([]string{}, session.GrantScope...),
				CreatedAt:        createdAt,
				Revoked:          false,
				TokenStats:       adminOAuthTokenStats{Exact: false},
				FlowType:         session.FlowType(),
				DeviceLabel:      session.DeviceLabel(),
			})
		}
		resp := adminOAuthAuthorizationListResponse{GeneratedAt: adminNowUTC(), UserID: targetUser.ID, IncludeRevoked: false, Total: len(items), Items: items}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthList, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultSuccess, map[string]any{"includeRevoked": false, "total": resp.Total, "hydraMode": true})
		return harukiAPIHelper.Responses.SuccessResponse(c, "success", &resp)
	}
}

func handleRevokeUserOAuth(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return withManagedUserMutation(apiHelper, adminAuditActionUserOAuthRevoke, func(c fiber.Ctx) error {
		targetUserID := strings.TrimSpace(c.Params("target_user_id"))
		if targetUserID == "" {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthRevoke, adminAuditTargetTypeUser, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingTargetUserID, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "target_user_id is required")
		}
		actorUserID, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthRevoke, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingUserSession, nil))
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		targetUser, err := visibleAdminTargetUsers(apiHelper.DBManager.DB.User.Query(), actorRole).Where(userSchema.IDEQ(targetUserID)).Select(userSchema.FieldID, userSchema.FieldRole, userSchema.FieldKratosIdentityID).Only(c.Context())
		if err != nil {
			if postgresql.IsNotFound(err) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthRevoke, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonTargetUserNotFound, nil))
				return harukiAPIHelper.ErrorNotFound(c, "user not found")
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthRevoke, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryTargetUserFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query target user")
		}
		if err := adminCoreModule.EnsureAdminCanManageTargetUser(actorUserID, actorRole, targetUser.ID, string(targetUser.Role)); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthRevoke, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonPermissionDenied, map[string]any{"actorRole": actorRole, "targetRole": adminCoreModule.NormalizeRole(string(targetUser.Role))}))
			return adminCoreModule.RespondFiberOrForbidden(c, err, "insufficient permissions")
		}
		clientID, err := parseAdminRevokeOAuthClientID(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthRevoke, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidRequestPayload, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid request payload")
		}
		hydraSubjects := oauth2Module.HydraSubjectsForUser(targetUser.ID, targetUser.KratosIdentityID)
		// Hydra's consent list omits grants whose tokens are still valid (a
		// skipped consent, a remembered one past its remember_for), so it only
		// gives an inexact count and never decides whether to revoke.
		revokedAuthorizations := 0
		revokedAuthorizationsExact := false
		if sessions, listErr := oauth2Module.ListHydraConsentSessionsForSubjects(c.Context(), hydraConfig, hydraSubjects); listErr == nil {
			for _, session := range sessions {
				if clientID == "" || session.ConsentRequest.Client.ClientID == clientID {
					revokedAuthorizations++
				}
			}
		}
		if _, _, err := oauth2Module.RevokeHydraConsentSessionsForSubjects(c.Context(), hydraConfig, clientID, hydraSubjects); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthRevoke, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonRevokeAuthorizationsFailed, map[string]any{"hydraMode": true}))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to revoke oauth authorizations")
		}
		// The answer is the same whether or not there was something to revoke;
		// only a client ID that Hydra does not know is an error.
		if clientID != "" && revokedAuthorizations == 0 {
			if _, clientErr := oauth2Module.GetHydraOAuthClient(c.Context(), hydraConfig, clientID); oauth2Module.IsHydraNotFoundError(clientErr) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthRevoke, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonClientNotFound, map[string]any{"clientId": clientID, "hydraMode": true}))
				return harukiAPIHelper.ErrorNotFound(c, "client not found")
			}
		}
		revokedTokens := 0
		revokedTokensExact := false
		var responseClientID *string
		metadata := map[string]any{"revokedAuthorizations": revokedAuthorizations, "revokedAuthorizationsExact": revokedAuthorizationsExact, "revokedTokens": revokedTokens, "revokedTokensExact": revokedTokensExact, "hydraMode": true}
		if clientID != "" {
			responseClientID = &clientID
			metadata["clientId"] = clientID
		}
		resp := adminRevokeOAuthResponse{UserID: targetUser.ID, ClientID: responseClientID, RevokedAuthorizations: revokedAuthorizations, RevokedAuthorizationsExact: &revokedAuthorizationsExact, RevokedTokens: revokedTokens, RevokedTokensExact: &revokedTokensExact}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserOAuthRevoke, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultSuccess, metadata)
		return harukiAPIHelper.Responses.SuccessResponse(c, "oauth authorizations revoked", &resp)
	})
}

func stableHydraAuthorizationID(consentRequestID string, clientID string) int {
	h := fnv.New32a()
	_, _ = h.Write([]byte(strings.TrimSpace(consentRequestID)))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(strings.TrimSpace(clientID)))
	return int(h.Sum32() & 0x7fffffff)
}
