package userauthorizesocial

import (
	"strconv"
	"time"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/authorizesocialplatforminfo"

	"github.com/gofiber/fiber/v3"
)

func handleUpdateAuthorizeSocialPlatform(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		toolboxUserID := c.Params("toolbox_user_id")
		result := harukiAPIHelper.SystemLogResultFailure
		reason, ended := "unknown", 0
		defer func() {
			userCoreModule.WriteUserAuditLog(c, apiHelper, "user.authorized_social_platform.update", result, toolboxUserID, map[string]any{
				"reason":           reason,
				"endedConnections": ended,
			})
		}()

		userAccountID, err := parseAuthorizeSocialPlatformID(c)
		if err != nil {
			reason = "invalid_platform_id"
			return harukiAPIHelper.ErrorBadRequest(c, "invalid id parameter")
		}
		payload, err := parseAuthorizeSocialPlatformPayload(c)
		if err != nil {
			reason = "invalid_payload"
			return harukiAPIHelper.ErrorBadRequest(c, err.Error())
		}
		ctx := c.Context()
		client := apiHelper.DBManager.DB.AuthorizeSocialPlatformInfo
		existing, err := client.Query().
			Where(
				authorizesocialplatforminfo.UserID(toolboxUserID),
				authorizesocialplatforminfo.PlatformIDEQ(userAccountID),
			).
			Select(authorizesocialplatforminfo.FieldID).
			Only(ctx)
		if err != nil {
			if postgresql.IsNotFound(err) {
				reason = "authorized_social_platform_not_found"
				return harukiAPIHelper.ErrorNotFound(c, "authorized social platform not found")
			}
			reason = "query_authorized_social_platform_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query social platform")
		}

		ended, err = connections.ChangeLegacy(ctx, apiHelper.DBManager.DB, toolboxUserID, connections.RevokedByUser, time.Now(), func(db *postgresql.Client) error {
			return db.AuthorizeSocialPlatformInfo.UpdateOne(existing).
				SetPlatform(payload.Platform).
				SetPlatformUserID(payload.UserID).
				SetComment(payload.Comment).
				SetAllowFastVerification(payload.AllowFastVerification).
				Exec(ctx)
		})
		if err != nil {
			if postgresql.IsConstraintError(err) {
				reason = "authorized_social_platform_conflict"
				return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusConflict, "authorized social platform conflict", nil)
			}
			reason = "update_authorized_social_platform_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to update social platform")
		}
		ud := authorizedSocialPlatformsAfterChange(c, client, toolboxUserID)
		result = harukiAPIHelper.SystemLogResultSuccess
		reason = "ok"
		return harukiAPIHelper.Responses.SuccessResponse(c, "authorized social platform updated", ud)
	}
}

func handleCreateAuthorizeSocialPlatform(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		toolboxUserID := c.Params("toolbox_user_id")
		result := harukiAPIHelper.SystemLogResultFailure
		reason := "unknown"
		defer func() {
			userCoreModule.WriteUserAuditLog(c, apiHelper, "user.authorized_social_platform.create", result, toolboxUserID, map[string]any{
				"reason": reason,
			})
		}()

		payload, err := parseAuthorizeSocialPlatformPayload(c)
		if err != nil {
			reason = "invalid_payload"
			return harukiAPIHelper.ErrorBadRequest(c, err.Error())
		}
		ctx := c.Context()
		client := apiHelper.DBManager.DB.AuthorizeSocialPlatformInfo
		ids, err := client.Query().
			Where(authorizesocialplatforminfo.UserID(toolboxUserID),
				authorizesocialplatforminfo.PlatformIDGT(0), authorizesocialplatforminfo.PlatformIDLTE(maxUserSocialGrants)).
			Select(authorizesocialplatforminfo.FieldPlatformID).
			Ints(ctx)
		if err != nil {
			reason = "query_authorized_social_platforms_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query social platforms")
		}
		var used [maxUserSocialGrants + 1]bool
		for _, id := range ids {
			used[id] = true
		}
		newPlatformID := 1
		for newPlatformID <= maxUserSocialGrants && used[newPlatformID] {
			newPlatformID++
		}
		if newPlatformID > maxUserSocialGrants {
			reason = "authorization_limit"
			return harukiAPIHelper.ErrorBadRequest(c, "social authorization limit reached")
		}
		_, err = client.Create().
			SetUserID(toolboxUserID).
			SetPlatform(payload.Platform).
			SetPlatformUserID(payload.UserID).
			SetPlatformID(newPlatformID).
			SetAllowFastVerification(payload.AllowFastVerification).
			SetNillableComment(func() *string {
				if payload.Comment == "" {
					return nil
				}
				return &payload.Comment
			}()).
			Save(ctx)
		if err != nil {
			if postgresql.IsConstraintError(err) {
				reason = "authorized_social_platform_conflict"
				return harukiAPIHelper.ErrorBadRequest(c, "a social platform entry with this platform_id already exists for the user")
			}
			reason = "create_authorized_social_platform_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to create social platform")
		}
		ud := authorizedSocialPlatformsAfterChange(c, client, toolboxUserID)
		result = harukiAPIHelper.SystemLogResultSuccess
		reason = "ok"
		return harukiAPIHelper.Responses.SuccessResponse(c, "authorized social platform created", ud)
	}
}

func handleCreateAuthorizeSocialPlatformAtID(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		toolboxUserID := c.Params("toolbox_user_id")
		result := harukiAPIHelper.SystemLogResultFailure
		reason := "unknown"
		defer func() {
			userCoreModule.WriteUserAuditLog(c, apiHelper, "user.authorized_social_platform.create", result, toolboxUserID, map[string]any{
				"reason": reason,
			})
		}()

		userAccountID, err := parseAuthorizeSocialPlatformID(c)
		if err != nil {
			reason = "invalid_platform_id"
			return harukiAPIHelper.ErrorBadRequest(c, "invalid id parameter")
		}
		if userAccountID > maxUserSocialGrants {
			reason = "invalid_platform_id"
			return harukiAPIHelper.ErrorBadRequest(c, "id exceeds the social authorization limit")
		}
		payload, err := parseAuthorizeSocialPlatformPayload(c)
		if err != nil {
			reason = "invalid_payload"
			return harukiAPIHelper.ErrorBadRequest(c, err.Error())
		}

		ctx := c.Context()
		client := apiHelper.DBManager.DB.AuthorizeSocialPlatformInfo
		_, err = client.Create().
			SetUserID(toolboxUserID).
			SetPlatform(payload.Platform).
			SetPlatformUserID(payload.UserID).
			SetPlatformID(userAccountID).
			SetAllowFastVerification(payload.AllowFastVerification).
			SetNillableComment(func() *string {
				if payload.Comment == "" {
					return nil
				}
				return &payload.Comment
			}()).
			Save(ctx)
		if err != nil {
			if postgresql.IsConstraintError(err) {
				reason = "authorized_social_platform_conflict"
				return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusConflict, "authorized social platform conflict", nil)
			}
			reason = "create_authorized_social_platform_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to create social platform")
		}

		ud := authorizedSocialPlatformsAfterChange(c, client, toolboxUserID)
		result = harukiAPIHelper.SystemLogResultSuccess
		reason = "ok"
		return harukiAPIHelper.Responses.SuccessResponse(c, "authorized social platform created", ud)
	}
}

func handleDeleteAuthorizeSocialPlatform(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		toolboxUserID := c.Params("toolbox_user_id")
		result := harukiAPIHelper.SystemLogResultFailure
		reason, ended := "unknown", 0
		defer func() {
			userCoreModule.WriteUserAuditLog(c, apiHelper, "user.authorized_social_platform.delete", result, toolboxUserID, map[string]any{
				"reason":           reason,
				"endedConnections": ended,
			})
		}()

		idParam := c.Params("id")
		authorizeSocialPlatformAccountID64, err := strconv.ParseInt(idParam, 10, 64)
		if err != nil {
			reason = "invalid_platform_id"
			return harukiAPIHelper.ErrorBadRequest(c, "invalid id parameter")
		}
		authorizeSocialPlatformAccountID := int(authorizeSocialPlatformAccountID64)
		ctx := c.Context()
		client := apiHelper.DBManager.DB.AuthorizeSocialPlatformInfo
		unlock, err := apiHelper.DBManager.DB.LockUserMutations(ctx, toolboxUserID)
		if err != nil {
			reason = "delete_authorized_social_platform_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to delete authorized social platform")
		}
		defer unlock()
		affected := 0
		ended, err = connections.ChangeLegacy(ctx, apiHelper.DBManager.DB, toolboxUserID, connections.RevokedByUser, time.Now(), func(db *postgresql.Client) (err error) {
			affected, err = db.AuthorizeSocialPlatformInfo.Delete().
				Where(
					authorizesocialplatforminfo.UserID(toolboxUserID),
					authorizesocialplatforminfo.PlatformIDEQ(authorizeSocialPlatformAccountID),
				).
				Exec(ctx)
			return err
		})
		if err != nil {
			reason = "delete_authorized_social_platform_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to delete authorized social platform")
		}
		if affected == 0 {
			reason = "authorized_social_platform_not_found"
			return harukiAPIHelper.ErrorNotFound(c, "authorized social platform not found")
		}
		ud := authorizedSocialPlatformsAfterChange(c, client, toolboxUserID)
		result = harukiAPIHelper.SystemLogResultSuccess
		reason = "ok"
		return harukiAPIHelper.Responses.SuccessResponse(c, "authorized social platform updated", ud)
	}
}
