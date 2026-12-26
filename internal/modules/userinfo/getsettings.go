package userinfo

import (
	"context"
	"strings"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
)

func loadCurrentUserData(
	c fiber.Ctx,
	apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers,
	userDataBuilder harukiAPIHelper.UserDataBuilder,
) (*harukiAPIHelper.HarukiToolboxUserData, *fiber.Error) {
	ctx := c.Context()
	userID, err := userCoreModule.CurrentUserID(c)
	if err != nil {
		return nil, fiber.NewError(fiber.StatusUnauthorized, "user not authenticated")
	}
	user, err := apiHelper.DBManager.DB.User.
		Query().
		Where(userSchema.IDEQ(userID)).
		WithSocialPlatformInfo().
		WithAuthorizedSocialPlatforms(postgresql.BoundSocialGrants).
		WithGameAccountBindings().
		WithIosScriptCode().
		Only(ctx)
	if err != nil {
		if postgresql.IsNotFound(err) {
			return nil, fiber.NewError(fiber.StatusUnauthorized, "invalid user session")
		}
		return nil, harukiAPIHelper.InternalError(c, err, "failed to query user settings")
	}
	var emailVerifiedOverride *bool
	if verified, ok := c.Locals("emailVerified").(bool); ok {
		emailVerifiedOverride = &verified
	} else if identityID, ok := c.Locals("identityID").(string); ok && strings.TrimSpace(identityID) != "" {
		fallback := false
		emailVerifiedOverride = &fallback
	}
	ud := userDataBuilder.BuildFromDBUserWithEmailVerified(user, emailVerifiedOverride)
	if err := addConnections(ctx, apiHelper, userID, &ud); err != nil {
		return nil, harukiAPIHelper.InternalError(c, err, "failed to query user settings")
	}
	// The flag describes the session's address, which is not the stored one
	// while a change waits for its confirmation.
	if email := userCoreModule.CurrentUserSessionEmail(c); email != "" {
		ud.EmailInfo.Email = email
	}
	if displayName, ok := c.Locals("displayName").(string); ok {
		trimmed := strings.TrimSpace(displayName)
		if trimmed != "" {
			ud.Name = &trimmed
		}
	}
	return &ud, nil
}

// addConnections fills in what depends on the user's connections. A user who has
// verified a QQ number there has it as their social account.
func addConnections(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, userID string, ud *harukiAPIHelper.HarukiToolboxUserData) error {
	policy, err := connections.LoadPolicy(ctx, apiHelper)
	if err != nil {
		return err
	}
	db := apiHelper.DBManager.DB
	features, err := connections.QQFeatures(ctx, db, policy, userID)
	if err != nil {
		return err
	}
	enabled := policy.EnabledFor(userID)
	ud.ConnectionsEnabled, ud.QQFeaturesEnabled = &enabled, &features
	if !enabled || ud.SocialPlatformInfo != nil && ud.SocialPlatformInfo.Verified {
		return nil
	}
	own, err := connections.VerifiedIdentity(ctx, db, userID)
	if err == nil && own != (connections.Identity{}) {
		ud.SocialPlatformInfo = &harukiAPIHelper.SocialPlatformInfo{Platform: own.Platform, UserID: own.PlatformUserID, Verified: true}
	}
	return err
}

func handleGetMe(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, userDataBuilder harukiAPIHelper.UserDataBuilder) fiber.Handler {
	return func(c fiber.Ctx) error {
		ud, loadErr := loadCurrentUserData(c, apiHelper, userDataBuilder)
		if loadErr != nil {
			return harukiAPIHelper.RespondError(c, loadErr)
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "success get current user", ud)
	}
}

func handleGetSettings(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, userDataBuilder harukiAPIHelper.UserDataBuilder) fiber.Handler {
	return func(c fiber.Ctx) error {
		ud, loadErr := loadCurrentUserData(c, apiHelper, userDataBuilder)
		if loadErr != nil {
			return harukiAPIHelper.RespondError(c, loadErr)
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "success get latest settings", ud)
	}
}
