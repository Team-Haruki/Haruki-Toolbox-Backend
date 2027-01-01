package userauthorizesocial

import (
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/authorizesocialplatforminfo"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// authorizedSocialPlatformsAfterChange is the list for the answer to a change that
// is stored. The change stays a success when the list cannot be read, which the
// answer then leaves out.
func authorizedSocialPlatformsAfterChange(c fiber.Ctx, client *postgresql.AuthorizeSocialPlatformInfoClient, toolboxUserID string) *harukiAPIHelper.HarukiToolboxUserData {
	ud, err := buildAuthorizedSocialPlatformUserData(c, client, toolboxUserID)
	if err != nil {
		harukiLogger.Warnf("Failed to read the authorized social platforms of user %s after a change: %v", toolboxUserID, err)
		return &harukiAPIHelper.HarukiToolboxUserData{}
	}
	return ud
}

func buildAuthorizedSocialPlatformUserData(
	ctx fiber.Ctx,
	client *postgresql.AuthorizeSocialPlatformInfoClient,
	toolboxUserID string,
) (*harukiAPIHelper.HarukiToolboxUserData, error) {
	query := client.Query().Where(authorizesocialplatforminfo.UserID(toolboxUserID))
	postgresql.BoundSocialGrants(query)
	infos, err := query.Order(authorizesocialplatforminfo.ByPlatformID()).Limit(maxUserSocialGrants).All(ctx.Context())
	if err != nil {
		return nil, err
	}
	resp := make([]harukiAPIHelper.AuthorizeSocialPlatformInfo, 0, len(infos))
	for _, i := range infos {
		resp = append(resp, harukiAPIHelper.AuthorizeSocialPlatformInfo{
			PlatformID:            i.PlatformID,
			Platform:              i.Platform,
			UserID:                i.PlatformUserID,
			Comment:               i.Comment,
			AllowFastVerification: i.AllowFastVerification,
		})
	}
	ud := harukiAPIHelper.HarukiToolboxUserData{
		AuthorizeSocialPlatformInfo: &resp,
	}
	return &ud, nil
}
