package userauthorizesocial

import (
	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"

	"github.com/gofiber/fiber/v3"
)

func verifyUserHasVerifiedSocialPlatform(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		toolboxUserID := c.Params("toolbox_user_id")
		ctx := c.Context()
		db := apiHelper.DBManager.DB
		unlock, err := userCoreModule.LockUser(ctx, db, toolboxUserID)
		if err != nil {
			return userCoreModule.RespondFiberOrInternal(c, err, "failed to reserve social authorization")
		}
		defer unlock()
		policy, err := connections.LoadPolicy(ctx, apiHelper)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to read the settings of connections")
		}
		if policy.EnabledFor(toolboxUserID) {
			return harukiAPIHelper.Responses.UpdatedDataResponse(c, fiber.StatusConflict, "connect the account under connections instead", &map[string]string{"code": "connections_enabled"})
		}
		info, err := db.SocialPlatformInfo.Query().
			Where(
				socialplatforminfo.UserSocialPlatformInfoEQ(toolboxUserID),
				socialplatforminfo.Verified(true),
			).First(ctx)
		if err != nil {
			if postgresql.IsNotFound(err) {
				return harukiAPIHelper.ErrorBadRequest(c, "user has no verified social platform info")
			}
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query social platform info")
		}
		if info == nil {
			return harukiAPIHelper.ErrorBadRequest(c, "user has no verified social platform info")
		}
		return c.Next()
	}
}

// isSupportedSocialPlatform leaves out Discord and Telegram, whose users can
// only be connected, see internal/platform/connections.
func isSupportedSocialPlatform(platform harukiAPIHelper.SocialPlatform) bool {
	return platform == harukiAPIHelper.SocialPlatformQQ || platform == harukiAPIHelper.SocialPlatformQQBot
}
