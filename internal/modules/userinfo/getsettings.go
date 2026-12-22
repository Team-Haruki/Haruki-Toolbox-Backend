package userinfo

import (
	"strings"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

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
		harukiLogger.Errorf("Failed to query user settings: %v", err)
		return nil, fiber.NewError(fiber.StatusInternalServerError, "failed to query user settings")
	}
	var emailVerifiedOverride *bool
	if verified, ok := c.Locals("emailVerified").(bool); ok {
		emailVerifiedOverride = &verified
	} else if identityID, ok := c.Locals("identityID").(string); ok && strings.TrimSpace(identityID) != "" {
		fallback := false
		emailVerifiedOverride = &fallback
	}
	ud := userDataBuilder.BuildFromDBUserWithEmailVerified(user, nil, emailVerifiedOverride)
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
