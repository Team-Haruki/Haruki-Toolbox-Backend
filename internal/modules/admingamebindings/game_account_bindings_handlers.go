package admingamebindings

import (
	"context"
	"strconv"
	"strings"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformPagination "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/pagination"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
)

// Seam for tests.
var mailAffectedUser = adminCoreModule.MailAffectedUser

func clearGlobalBindingPublicCaches(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, server, gameUserID string) {
	if apiHelper == nil || apiHelper.DBManager == nil || apiHelper.DBManager.Redis == nil {
		return
	}
	parsedUserID, err := strconv.ParseInt(strings.TrimSpace(gameUserID), 10, 64)
	if err != nil {
		return
	}
	ctx, cancel := harukiAPIHelper.CleanupContext(ctx)
	defer cancel()
	_ = apiHelper.DBManager.Redis.ClearPublicGameDataCaches(ctx, server, parsedUserID)
}

func handleAdminListGlobalGameAccountBindings(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		_, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}

		filters, err := parseAdminGlobalGameBindingQueryFilters(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalList, adminAuditTargetTypeGameAccount, adminAuditTargetIDAll, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidQueryFilters, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid query filters")
		}

		dbCtx := c.Context()
		baseQuery := applyAdminGlobalGameBindingFilters(apiHelper.DBManager.DB.GameAccountBinding.Query(), filters, actorRole)

		total, err := baseQuery.Clone().Count(dbCtx)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalList, adminAuditTargetTypeGameAccount, adminAuditTargetIDAll, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonCountBindingsFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, "failed to count game account bindings")
		}

		offset := (filters.Page - 1) * filters.PageSize
		rows, err := applyAdminGlobalGameBindingSort(baseQuery.Clone(), filters.Sort).
			Limit(filters.PageSize).
			Offset(offset).
			WithUser(func(query *postgresql.UserQuery) {
				query.Select(userSchema.FieldID, userSchema.FieldName, userSchema.FieldEmail, userSchema.FieldRole)
			}).
			All(dbCtx)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalList, adminAuditTargetTypeGameAccount, adminAuditTargetIDAll, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryBindingsFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, "failed to query game account bindings")
		}

		totalPages := platformPagination.CalculateTotalPages(total, filters.PageSize)
		resp := adminGlobalGameBindingListResponse{
			GeneratedAt: adminNowUTC(),
			Page:        filters.Page,
			PageSize:    filters.PageSize,
			Total:       total,
			TotalPages:  totalPages,
			HasMore:     platformPagination.HasMoreByOffset(filters.Page, filters.PageSize, total),
			Sort:        filters.Sort,
			Filters: adminGlobalGameBindingAppliedFilters{
				Query:      filters.Query,
				Server:     filters.Server,
				GameUserID: filters.GameUserID,
				UserID:     filters.UserID,
				Verified:   filters.Verified,
			},
			Items: buildAdminGlobalGameBindingItems(rows),
		}

		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalList, adminAuditTargetTypeGameAccount, adminAuditTargetIDAll, harukiAPIHelper.SystemLogResultSuccess, map[string]any{
			"total": total,
		})
		return harukiAPIHelper.Responses.SuccessResponse(c, "success", &resp)
	}
}

func handleAdminDeleteGlobalGameAccountBinding(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		actorUserID, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}

		server, gameUserID, err := parseAdminGameBindingPath(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalDelete, adminAuditTargetTypeGameAccount, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidPathParams, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid path params")
		}

		row, err := queryGameBindingWithOwner(c, apiHelper, server, gameUserID)
		if err != nil {
			if postgresql.IsNotFound(err) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalDelete, adminAuditTargetTypeGameAccount, server+":"+gameUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonBindingNotFound, nil))
				return harukiAPIHelper.ErrorNotFound(c, "binding not found")
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalDelete, adminAuditTargetTypeGameAccount, server+":"+gameUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryBindingFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, "failed to query binding")
		}
		if err := ensureAdminCanManageBindingOwner(actorUserID, actorRole, row); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalDelete, adminAuditTargetTypeGameAccount, server+":"+gameUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonPermissionDenied, nil))
			return adminCoreModule.RespondFiberOrForbidden(c, err, "insufficient permissions")
		}

		if err := mutateManagedGameBinding(c, apiHelper, row, actorUserID, actorRole, ""); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalDelete, adminAuditTargetTypeGameAccount, server+":"+gameUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonDeleteBindingFailed, nil))
			return adminCoreModule.RespondFiberOrInternal(c, err, "failed to delete binding")
		}

		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalDelete, adminAuditTargetTypeGameAccount, server+":"+gameUserID, harukiAPIHelper.SystemLogResultSuccess, map[string]any{
			"sourceUserID": row.Edges.User.ID,
		})
		return harukiAPIHelper.Responses.SuccessResponse[string](c, "binding deleted", nil)
	}
}

func handleAdminReassignGlobalGameAccountBinding(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		actorUserID, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}

		server, gameUserID, err := parseAdminGameBindingPath(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalReassign, adminAuditTargetTypeGameAccount, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidPathParams, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid path params")
		}

		targetUserID, err := parseAdminGameBindingReassignPayload(c)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalReassign, adminAuditTargetTypeGameAccount, server+":"+gameUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidRequestPayload, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid request payload")
		}

		targetUser, err := queryManageableTargetUserByID(c, apiHelper, actorUserID, actorRole, targetUserID)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalReassign, adminAuditTargetTypeGameAccount, server+":"+gameUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidTargetUser, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid target user")
		}

		row, err := queryGameBindingWithOwner(c, apiHelper, server, gameUserID)
		if err != nil {
			if postgresql.IsNotFound(err) {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalReassign, adminAuditTargetTypeGameAccount, server+":"+gameUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonBindingNotFound, nil))
				return harukiAPIHelper.ErrorNotFound(c, "binding not found")
			}
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalReassign, adminAuditTargetTypeGameAccount, server+":"+gameUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonQueryBindingFailed, nil))
			return harukiAPIHelper.ErrorInternal(c, "failed to query binding")
		}
		if err := ensureAdminCanManageBindingOwner(actorUserID, actorRole, row); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalReassign, adminAuditTargetTypeGameAccount, server+":"+gameUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonPermissionDenied, nil))
			return adminCoreModule.RespondFiberOrForbidden(c, err, "insufficient permissions")
		}

		resp := adminGlobalGameBindingReassignResponse{
			Server:       server,
			GameUserID:   gameUserID,
			FromUserID:   row.Edges.User.ID,
			TargetUserID: targetUser.ID,
			Changed:      row.Edges.User.ID != targetUser.ID,
		}
		if resp.Changed {
			if err := mutateManagedGameBinding(c, apiHelper, row, actorUserID, actorRole, targetUser.ID); err != nil {
				adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalReassign, adminAuditTargetTypeGameAccount, server+":"+gameUserID, harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonReassignBindingFailed, nil))
				return adminCoreModule.RespondFiberOrInternal(c, err, "failed to reassign binding")
			}
		}

		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalReassign, adminAuditTargetTypeGameAccount, server+":"+gameUserID, harukiAPIHelper.SystemLogResultSuccess, map[string]any{
			"sourceUserID": row.Edges.User.ID,
			"targetUserID": targetUser.ID,
			"changed":      resp.Changed,
		})
		return harukiAPIHelper.Responses.SuccessResponse(c, "binding reassigned", &resp)
	}
}

func handleAdminBatchDeleteGlobalGameAccountBindings(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		actorUserID, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}

		var payload adminGlobalGameBindingBatchDeletePayload
		if err := c.Bind().Body(&payload); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalBatchDelete, adminAuditTargetTypeGameAccount, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidRequestPayload, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request payload")
		}
		items, err := sanitizeAdminBatchGameBindingRefs(payload.Items)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalBatchDelete, adminAuditTargetTypeGameAccount, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidItems, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid items")
		}

		results := make([]adminGlobalGameBindingBatchDeleteItemResult, 0, len(items))
		changed := make([]map[string]any, 0, len(items))
		successCount := 0
		for _, item := range items {
			result := adminGlobalGameBindingBatchDeleteItemResult{
				Server:     item.Server,
				GameUserID: item.GameUserID,
			}

			row, err := queryGameBindingWithOwner(c, apiHelper, item.Server, item.GameUserID)
			if err != nil {
				if postgresql.IsNotFound(err) {
					result.Code = adminFailureReasonBindingNotFound
					result.Message = "binding not found"
					results = append(results, result)
					continue
				}
				result.Code = adminFailureReasonQueryBindingFailed
				result.Message = "failed to query binding"
				results = append(results, result)
				continue
			}

			if err := ensureAdminCanManageBindingOwner(actorUserID, actorRole, row); err != nil {
				result.Code = adminFailureReasonPermissionDenied
				result.Message = "insufficient permissions"
				results = append(results, result)
				continue
			}

			if err := mutateManagedGameBinding(c, apiHelper, row, actorUserID, actorRole, ""); err != nil {
				result.Code = adminBatchResultCodeDeleteBindingFailed
				result.Message = "failed to delete binding"
				if denied, ok := err.(*fiber.Error); ok && denied.Code == fiber.StatusForbidden {
					result.Code = adminFailureReasonPermissionDenied
					result.Message = denied.Message
				}
				results = append(results, result)
				continue
			}

			changed = append(changed, map[string]any{"server": item.Server, "gameUserID": item.GameUserID, "sourceUserID": row.Edges.User.ID})
			result.Success = true
			successCount++
			results = append(results, result)
		}

		resp := adminGlobalGameBindingBatchDeleteResponse{
			Total:   len(items),
			Success: successCount,
			Failed:  len(items) - successCount,
			Results: results,
		}
		resultState := harukiAPIHelper.SystemLogResultSuccess
		if resp.Failed > 0 {
			resultState = harukiAPIHelper.SystemLogResultFailure
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalBatchDelete, adminAuditTargetTypeGameAccount, adminAuditTargetIDBatch, resultState, map[string]any{
			"total":    resp.Total,
			"success":  resp.Success,
			"failed":   resp.Failed,
			"bindings": changed,
		})
		return harukiAPIHelper.Responses.SuccessResponse(c, "success", &resp)
	}
}

func handleAdminBatchReassignGlobalGameAccountBindings(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		actorUserID, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}

		var payload adminGlobalGameBindingBatchReassignPayload
		if err := c.Bind().Body(&payload); err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalBatchReassign, adminAuditTargetTypeGameAccount, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidRequestPayload, nil))
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request payload")
		}
		items, err := sanitizeAdminBatchGameBindingReassignItems(payload.Items)
		if err != nil {
			adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalBatchReassign, adminAuditTargetTypeGameAccount, "", harukiAPIHelper.SystemLogResultFailure, adminCoreModule.AdminFailureMetadata(adminFailureReasonInvalidItems, nil))
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid items")
		}

		targetUserCache := make(map[string]*postgresql.User, len(items))
		results := make([]adminGlobalGameBindingBatchReassignItemResult, 0, len(items))
		changed := make([]map[string]any, 0, len(items))
		successCount := 0
		for _, item := range items {
			result := adminGlobalGameBindingBatchReassignItemResult{
				Server:       item.Server,
				GameUserID:   item.GameUserID,
				TargetUserID: item.TargetUserID,
			}

			row, err := queryGameBindingWithOwner(c, apiHelper, item.Server, item.GameUserID)
			if err != nil {
				if postgresql.IsNotFound(err) {
					result.Code = adminFailureReasonBindingNotFound
					result.Message = "binding not found"
					results = append(results, result)
					continue
				}
				result.Code = adminFailureReasonQueryBindingFailed
				result.Message = "failed to query binding"
				results = append(results, result)
				continue
			}

			if err := ensureAdminCanManageBindingOwner(actorUserID, actorRole, row); err != nil {
				result.Code = adminFailureReasonPermissionDenied
				result.Message = "insufficient permissions"
				results = append(results, result)
				continue
			}

			targetUser, ok := targetUserCache[item.TargetUserID]
			if !ok {
				targetUser, err = queryManageableTargetUserByID(c, apiHelper, actorUserID, actorRole, item.TargetUserID)
				if err != nil {
					result.Code = adminBatchResultCodeInvalidTargetUser
					if fiberErr, ok := err.(*fiber.Error); ok {
						result.Message = fiberErr.Message
					} else {
						result.Message = "invalid target user"
					}
					results = append(results, result)
					continue
				}
				targetUserCache[item.TargetUserID] = targetUser
			}

			result.FromUserID = row.Edges.User.ID
			result.Changed = row.Edges.User.ID != targetUser.ID
			if result.Changed {
				if err := mutateManagedGameBinding(c, apiHelper, row, actorUserID, actorRole, targetUser.ID); err != nil {
					result.Code = adminBatchResultCodeReassignBindingFailed
					result.Message = "failed to reassign binding"
					if denied, ok := err.(*fiber.Error); ok && denied.Code == fiber.StatusForbidden {
						result.Code = adminFailureReasonPermissionDenied
						result.Message = denied.Message
					}
					results = append(results, result)
					continue
				}
				changed = append(changed, map[string]any{"server": item.Server, "gameUserID": item.GameUserID, "sourceUserID": result.FromUserID, "targetUserID": targetUser.ID})
			}

			result.Success = true
			successCount++
			results = append(results, result)
		}

		resp := adminGlobalGameBindingBatchReassignResponse{
			Total:   len(items),
			Success: successCount,
			Failed:  len(items) - successCount,
			Results: results,
		}
		resultState := harukiAPIHelper.SystemLogResultSuccess
		if resp.Failed > 0 {
			resultState = harukiAPIHelper.SystemLogResultFailure
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionGameAccountGlobalBatchReassign, adminAuditTargetTypeGameAccount, adminAuditTargetIDBatch, resultState, map[string]any{
			"total":    resp.Total,
			"success":  resp.Success,
			"failed":   resp.Failed,
			"bindings": changed,
		})
		return harukiAPIHelper.Responses.SuccessResponse(c, "success", &resp)
	}
}
