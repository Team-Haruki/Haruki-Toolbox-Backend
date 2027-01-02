package usersocial

import (
	"context"
	"time"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"

	"github.com/gofiber/fiber/v3"
)

// clearSocialPlatformResponse tells how many authorizations for social accounts
// went with the link: they are only valid together with it.
type clearSocialPlatformResponse struct {
	DeletedGrants int `json:"deletedGrants"`
}

// clearSocialPlatform ends the user's own QQ link. Users of connections keep the
// others that they have connected.
func clearSocialPlatform(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, userID string) (links, grants int, err error) {
	db, now := apiHelper.DBManager.DB, time.Now()
	policy, err := connections.LoadPolicy(ctx, apiHelper)
	if err != nil {
		return 0, 0, err
	}
	if !policy.EnabledFor(userID) {
		ended, err := connections.RevokeAll(ctx, db, userID, connections.RevokedByUser, now)
		return ended.Links + ended.Connections, ended.Grants, err
	}
	// A link that was never verified is shown as well, and there is no other way
	// to remove it.
	links, err = db.SocialPlatformInfo.Delete().
		Where(socialplatforminfo.UserSocialPlatformInfoEQ(userID), socialplatforminfo.VerifiedEQ(false)).Exec(ctx)
	if err != nil {
		return 0, 0, err
	}
	identity, err := connections.VerifiedIdentity(ctx, db, userID)
	if err != nil || identity == (connections.Identity{}) {
		return links, 0, err
	}
	ended, err := connections.Revoke(ctx, db, userID, identity, connections.RevokedByUser, now)
	if ended {
		links++
	}
	return links, 0, err
}

func handleClearSocialPlatform(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		ctx := c.Context()
		userID, err := userCoreModule.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}
		result := harukiAPIHelper.SystemLogResultFailure
		reason := "unknown"
		var resp clearSocialPlatformResponse
		defer func() {
			userCoreModule.WriteUserAuditLog(c, apiHelper, "user.social_platform.clear", result, userID, map[string]any{
				"reason":        reason,
				"deletedGrants": resp.DeletedGrants,
			})
		}()

		db := apiHelper.DBManager.DB
		unlock, err := userCoreModule.LockUser(ctx, db, userID)
		if err != nil {
			reason = userCoreModule.LockFailureReason(err, "lock_social_platform_failed")
			return userCoreModule.RespondFiberOrInternal(c, err, "failed to reserve social platform update")
		}
		defer unlock()
		links, grants, err := clearSocialPlatform(ctx, apiHelper, userID)
		if err != nil {
			reason = "clear_social_platform_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to clear social platform info")
		}
		if links+grants == 0 {
			reason = "social_platform_not_found"
			return harukiAPIHelper.ErrorBadRequest(c, "no social platform info found")
		}

		result = harukiAPIHelper.SystemLogResultSuccess
		reason = "ok"
		resp.DeletedGrants = grants
		return harukiAPIHelper.Responses.SuccessResponse(c, "social platform info cleared successfully", &resp)
	}
}
