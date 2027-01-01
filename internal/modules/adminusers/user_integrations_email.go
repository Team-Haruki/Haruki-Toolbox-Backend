package adminusers

import (
	"errors"
	"strings"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// Seam for tests.
var mailAffectedUser = adminCoreModule.MailAffectedUser

const (
	adminLocalMirrorRetryAttempts = 3
	adminLocalMirrorRetryInterval = 150 * time.Millisecond
)

func resolveAdminUserEmailUpdateFinalizeOutcome(localMirrorFailed, sessionClearFailed, unconfirmed bool) (status int, message string, auditResult string) {
	if localMirrorFailed && sessionClearFailed {
		return fiber.StatusInternalServerError, "user email updated in identity provider, but local mirror sync failed and some sessions were not cleared", harukiAPIHelper.SystemLogResultFailure
	}
	if localMirrorFailed {
		return fiber.StatusInternalServerError, "user email updated in identity provider, but local mirror sync failed", harukiAPIHelper.SystemLogResultFailure
	}
	if unconfirmed && sessionClearFailed {
		return fiber.StatusOK, "user email updated, but it could not be confirmed that the new address lasts, and some sessions were not cleared", harukiAPIHelper.SystemLogResultFailure
	}
	if unconfirmed {
		return fiber.StatusOK, "user email updated, but it could not be confirmed that the new address lasts", harukiAPIHelper.SystemLogResultFailure
	}
	if sessionClearFailed {
		return fiber.StatusOK, "user email updated, but failed to clear user sessions", harukiAPIHelper.SystemLogResultSuccess
	}
	return fiber.StatusOK, "user email updated", harukiAPIHelper.SystemLogResultSuccess
}

func handleUpdateUserEmail(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return withManagedUserMutation(apiHelper, adminAuditActionUserEmailUpdate, func(c fiber.Ctx) error {
		const action = adminAuditActionUserEmailUpdate
		targetUser, err := resolveManageableTargetUser(c, apiHelper, action)
		if err != nil {
			return adminCoreModule.RespondFiberOrInternal(c, err, "failed to resolve target user")
		}
		actorUserID, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingUserSession, nil))
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}

		payload, err := parseAdminManagedEmailPayload(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidRequestPayload, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid request payload")
		}

		userConflict, err := apiHelper.DBManager.DB.User.Query().
			Where(
				userSchema.EmailEqualFold(payload.Email),
				userSchema.IDNEQ(targetUser.ID),
			).
			Exist(c.Context())
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryUserConflictFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to check email conflict")
		}
		if userConflict {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonEmailConflict, nil))
			return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusConflict, "email already in use", nil)
		}
		var change harukiAPIHelper.KratosChange
		kratosUpdated := false
		localMirrorFailed := false
		localMirrorFailReason := ""
		if apiHelper != nil && apiHelper.SessionHandler != nil && apiHelper.SessionHandler.UsesKratosProvider() &&
			targetUser.KratosIdentityID != nil && strings.TrimSpace(*targetUser.KratosIdentityID) != "" {
			change, err = apiHelper.SessionHandler.UpdateKratosEmailByIdentityID(harukiAPIHelper.WithHTTPRequestMetadata(c.Context(), c.Get("User-Agent"), c.IP()), strings.TrimSpace(*targetUser.KratosIdentityID), payload.Email)
			if err != nil {
				switch {
				case harukiAPIHelper.IsKratosIdentityConflictError(err):
					adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonEmailConflict, map[string]any{
						"provider": "kratos",
					}))
					return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusConflict, "email already in use", nil)
				case harukiAPIHelper.IsKratosIdentityUnmappedError(err):
					adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonTargetUserNotFound, map[string]any{
						"provider": "kratos",
					}))
					return harukiAPIHelper.ErrorNotFound(c, "user identity not found")
				case harukiAPIHelper.IsIdentityProviderUnavailableError(err):
					adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonIdentityProviderUnavailable, map[string]any{
						"provider": "kratos",
					}))
					return harukiAPIHelper.ErrorInternal(c, err, "identity provider unavailable")
				default:
					adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonUpdateUserEmailFailed, map[string]any{
						"provider": "kratos",
					}))
					return harukiAPIHelper.ErrorInternal(c, err, "failed to update user email")
				}
			}
			kratosUpdated = true
		}

		affected := 0
		err = harukiAPIHelper.RetryOperation(c.Context(), adminLocalMirrorRetryAttempts, adminLocalMirrorRetryInterval, func() error {
			nextAffected, updateErr := applyManagedTargetUserUpdateGuards(
				apiHelper.DBManager.DB.User.Update().SetEmail(payload.Email),
				actorUserID,
				actorRole,
				targetUser.ID,
			).Save(c.Context())
			if updateErr == nil {
				affected = nextAffected
			}
			return updateErr
		})
		if err != nil {
			if !kratosUpdated {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonUpdateUserEmailFailed, nil))
				return harukiAPIHelper.ErrorInternal(c, err, "failed to update user email")
			}
			localMirrorFailed = true
			localMirrorFailReason = "update_user_email_failed"
			harukiAPIHelper.SetErrorCause(c, err)
		}
		if err == nil && affected == 0 {
			if !kratosUpdated {
				missErr := resolveManagedTargetUserUpdateMiss(c, apiHelper, actorUserID, actorRole, targetUser.ID)
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonPermissionDenied, map[string]any{
					"guardedUpdateMiss": true,
				}))
				return adminCoreModule.RespondFiberOrInternal(c, missErr, "failed to update user email")
			}
			localMirrorFailed = true
			localMirrorFailReason = "guarded_update_miss"
			harukiAPIHelper.SetErrorCause(c, errors.New("the user is gone or has another role since the request started"))
		}

		resp := adminUserEmailResponse{
			UserID:   targetUser.ID,
			Email:    payload.Email,
			Verified: false,
		}
		sessionClearFailed := clearManagedUserSessions(c.Context(), apiHelper, targetUser.KratosIdentityID)

		// The address decides who can recover the account, so its previous
		// holder hears about the change even when a later step failed.
		if !strings.EqualFold(strings.TrimSpace(targetUser.Email), payload.Email) {
			mailAffectedUser(apiHelper, targetUser.ID, targetUser.Email, mailtemplate.AccountEmailChangedByAdmin(adminNow()))
		}

		if kratosUpdated {
			resp.ChangeUnconfirmed = changeUnconfirmed(c, change, targetUser.ID, true)
			resp.RemainingSignInMethods, err = apiHelper.SessionHandler.KratosSignInMethods(c.Context(), *targetUser.KratosIdentityID)
			if err != nil {
				harukiLogger.Warnf("Failed to list the sign-in methods after an admin changed the address: user=%s err=%v", targetUser.ID, err)
			}
		}

		metadata := map[string]any{
			"email":              payload.Email,
			"previousEmail":      targetUser.Email,
			"verified":           resp.Verified,
			"localMirrorFailed":  localMirrorFailed,
			"sessionClearFailed": sessionClearFailed,
			"changeUnconfirmed":  resp.ChangeUnconfirmed,
		}
		if localMirrorFailReason != "" {
			metadata["localMirrorFailReason"] = localMirrorFailReason
		}

		status, message, auditResult := resolveAdminUserEmailUpdateFinalizeOutcome(localMirrorFailed, sessionClearFailed, resp.ChangeUnconfirmed)
		if auditResult != harukiAPIHelper.SystemLogResultSuccess {
			reason := adminFailureReasonUpdateUserEmailFailed
			if !localMirrorFailed {
				reason = adminFailureReasonChangeUnconfirmed
			}
			metadata = adminCoreModule.AdminFailureMetadata(reason, metadata)
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, action, adminAuditTargetTypeUser, targetUser.ID, auditResult, metadata)
		if status == fiber.StatusOK {
			return harukiAPIHelper.Responses.SuccessResponse(c, message, &resp)
		}
		return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, status, message, nil)
	})
}
