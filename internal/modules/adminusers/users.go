package adminusers

import (
	"strings"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformPagination "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/pagination"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
)

func handleListUsers(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		actorUserID, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		filters, err := parseAdminUserQueryFilters(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid query filters")
		}

		dbCtx := c.Context()
		baseQuery := scopeAdminUserQueryForActor(
			applyAdminUserQueryFilters(apiHelper.DBManager.DB.User.Query(), filters),
			actorUserID,
			actorRole,
		)

		total, err := baseQuery.Clone().Count(dbCtx)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to count users")
		}

		offset := (filters.Page - 1) * filters.PageSize
		rows, err := applyAdminUsersSort(baseQuery.Clone(), filters.Sort).
			Limit(filters.PageSize).
			Offset(offset).
			Select(
				userSchema.FieldID,
				userSchema.FieldName,
				userSchema.FieldEmail,
				userSchema.FieldRole,
				userSchema.FieldBanned,
				userSchema.FieldAllowCnMysekai,
				userSchema.FieldTicketEmailNotificationsEnabled,
				userSchema.FieldBanReason,
				userSchema.FieldCreatedAt,
			).
			All(dbCtx)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query users")
		}

		totalPages := platformPagination.CalculateTotalPages(total, filters.PageSize)

		resp := adminUserListResponse{
			GeneratedAt: adminNowUTC(),
			Page:        filters.Page,
			PageSize:    filters.PageSize,
			Total:       total,
			TotalPages:  totalPages,
			HasMore:     platformPagination.HasMoreByOffset(filters.Page, filters.PageSize, total),
			Sort:        filters.Sort,
			Filters: adminUserAppliedFilters{
				Query:          filters.Query,
				Role:           filters.Role,
				Banned:         filters.Banned,
				AllowCNMysekai: filters.AllowCNMysekai,
				CreatedFrom:    filters.CreatedFrom,
				CreatedTo:      filters.CreatedTo,
			},
			Items: buildAdminUserListItems(rows),
		}

		return harukiAPIHelper.Responses.SuccessResponse(c, "success", &resp)
	}
}

// handleBanUser takes no reservation before the ban is stored and the sessions
// are ended: the user could hold it up by keeping themselves busy. It only waits
// for one afterwards, to know that nothing from before the ban still runs. The
// OAuth2 grants stay: a ban closes Toolbox, not the applications the user has
// signed in to with this account, and Toolbox itself refuses the tokens of a
// banned user.
func handleBanUser(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		targetUserID := strings.TrimSpace(c.Params("target_user_id"))
		if targetUserID == "" {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserBan, adminAuditTargetTypeUser, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingTargetUserID, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "target_user_id is required")
		}

		actorUserID, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserBan, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingUserSession, nil))
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}

		var payload updateUserBanPayload
		if len(c.Body()) > 0 {
			if err := c.Bind().Body(&payload); err != nil {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserBan, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidRequestPayload, nil))
				return harukiAPIHelper.ErrorBadRequest(c, "invalid request payload")
			}
		}

		reason, err := sanitizeBanReason(payload.Reason)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserBan, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidBanReason, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid ban reason")
		}

		targetUser, err := visibleAdminTargetUsers(apiHelper.DBManager.DB.User.Query(), actorRole).
			Where(userSchema.IDEQ(targetUserID)).
			Select(
				userSchema.FieldID,
				userSchema.FieldRole,
				userSchema.FieldBanned,
				userSchema.FieldBanReason,
				userSchema.FieldKratosIdentityID,
			).
			Only(c.Context())
		if err != nil {
			if postgresql.IsNotFound(err) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserBan, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonTargetUserNotFound, nil))
				return harukiAPIHelper.ErrorNotFound(c, "user not found")
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserBan, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryTargetUserFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query target user")
		}

		if err := adminCoreModule.EnsureAdminCanManageTargetUser(actorUserID, actorRole, targetUser.ID, string(targetUser.Role)); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserBan, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonPermissionDenied, map[string]any{
				"actorRole":  actorRole,
				"targetRole": adminCoreModule.NormalizeRole(string(targetUser.Role)),
			}))
			return adminCoreModule.RespondFiberOrForbidden(c, err, "insufficient permissions")
		}

		update := applyManagedTargetUserUpdateGuards(
			apiHelper.DBManager.DB.User.Update().SetBanned(true),
			actorUserID,
			actorRole,
			targetUser.ID,
		)
		if reason != nil {
			update.SetBanReason(*reason)
		} else {
			update.ClearBanReason()
		}

		affected, err := update.Save(c.Context())
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserBan, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonBanUserFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to ban user")
		}
		if affected == 0 {
			missErr := resolveManagedTargetUserUpdateMiss(c, apiHelper, actorUserID, actorRole, targetUser.ID)
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserBan, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonPermissionDenied, map[string]any{
				"guardedUpdateMiss": true,
			}))
			return adminCoreModule.RespondFiberOrInternal(c, missErr, "failed to ban user")
		}

		// The row is not read again for the answer: were that to fail, the access of
		// the banned user would not be ended.
		clearedSessions := !clearManagedUserSessions(c.Context(), apiHelper, targetUser.KratosIdentityID)
		busy := awaitRunningOperations(c.Context(), newTargetLocks(apiHelper.DBManager.DB), targetUser.ID)
		resp := userBanStatusResponse{
			UserID:           targetUser.ID,
			Role:             adminCoreModule.NormalizeRole(string(targetUser.Role)),
			Banned:           true,
			BanReason:        reason,
			ClearedSessions:  &clearedSessions,
			OperationRunning: busy,
		}

		result := harukiAPIHelper.SystemLogResultSuccess
		metadata := map[string]any{
			"hasReason":          reason != nil,
			"clearedSessions":    clearedSessions,
			"sessionClearFailed": !clearedSessions,
			"operationRunning":   busy,
		}
		// The ban holds, but the log does not call the action complete.
		switch {
		case !clearedSessions:
			result = harukiAPIHelper.SystemLogResultFailure
			metadata = adminCoreModule.AdminFailureMetadata(adminFailureReasonClearSessionsFailed, metadata)
		case busy:
			result = harukiAPIHelper.SystemLogResultFailure
			metadata = adminCoreModule.AdminFailureMetadata(adminFailureReasonUserBusy, metadata)
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserBan, adminAuditTargetTypeUser, targetUser.ID, result, metadata)
		return harukiAPIHelper.Responses.SuccessResponse(c, banMessage(!clearedSessions, busy), &resp)
	}
}

func handleUnbanUser(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		targetUserID := strings.TrimSpace(c.Params("target_user_id"))
		if targetUserID == "" {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserUnban, adminAuditTargetTypeUser, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingTargetUserID, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "target_user_id is required")
		}

		actorUserID, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserUnban, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonMissingUserSession, nil))
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}

		targetUser, err := visibleAdminTargetUsers(apiHelper.DBManager.DB.User.Query(), actorRole).
			Where(userSchema.IDEQ(targetUserID)).
			Select(userSchema.FieldID, userSchema.FieldRole).
			Only(c.Context())
		if err != nil {
			if postgresql.IsNotFound(err) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserUnban, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonTargetUserNotFound, nil))
				return harukiAPIHelper.ErrorNotFound(c, "user not found")
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserUnban, adminAuditTargetTypeUser, targetUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryTargetUserFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query target user")
		}

		if err := adminCoreModule.EnsureAdminCanManageTargetUser(actorUserID, actorRole, targetUser.ID, string(targetUser.Role)); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserUnban, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonPermissionDenied, map[string]any{
				"actorRole":  actorRole,
				"targetRole": adminCoreModule.NormalizeRole(string(targetUser.Role)),
			}))
			return adminCoreModule.RespondFiberOrForbidden(c, err, "insufficient permissions")
		}

		affected, err := applyManagedTargetUserUpdateGuards(
			apiHelper.DBManager.DB.User.Update().
				SetBanned(false).
				ClearBanReason(),
			actorUserID,
			actorRole,
			targetUser.ID,
		).Save(c.Context())
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserUnban, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonUnbanUserFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to unban user")
		}
		if affected == 0 {
			missErr := resolveManagedTargetUserUpdateMiss(c, apiHelper, actorUserID, actorRole, targetUser.ID)
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserUnban, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonPermissionDenied, map[string]any{
				"guardedUpdateMiss": true,
			}))
			return adminCoreModule.RespondFiberOrInternal(c, missErr, "failed to unban user")
		}

		updatedUser, err := visibleAdminTargetUsers(apiHelper.DBManager.DB.User.Query(), actorRole).
			Where(userSchema.IDEQ(targetUser.ID)).
			Select(userSchema.FieldID, userSchema.FieldRole, userSchema.FieldBanned).
			Only(c.Context())
		if err != nil {
			if postgresql.IsNotFound(err) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserUnban, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonTargetUserNotFound, nil))
				return harukiAPIHelper.ErrorNotFound(c, "user not found")
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserUnban, adminAuditTargetTypeUser, targetUser.ID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryTargetUserFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query target user")
		}

		resp := userBanStatusResponse{
			UserID: updatedUser.ID,
			Role:   adminCoreModule.NormalizeRole(string(updatedUser.Role)),
			Banned: updatedUser.Banned,
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionUserUnban, adminAuditTargetTypeUser, updatedUser.ID, harukiAPIHelper.SystemLogResultSuccess, nil)
		return harukiAPIHelper.Responses.SuccessResponse(c, "user unbanned", &resp)
	}
}
