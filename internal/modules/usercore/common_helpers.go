package usercore

import (
	"context"
	"strconv"
	"strings"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

func CurrentUserID(c fiber.Ctx) (string, error) {
	userID, ok := c.Locals("userID").(string)
	userID = strings.TrimSpace(userID)
	if !ok || userID == "" {
		return "", fiber.NewError(fiber.StatusUnauthorized, "user not authenticated")
	}
	return userID, nil
}

func CurrentKratosIdentityID(c fiber.Ctx) (string, error) {
	identityID, ok := c.Locals("identityID").(string)
	identityID = strings.TrimSpace(identityID)
	if !ok || identityID == "" {
		return "", fiber.NewError(fiber.StatusUnauthorized, "kratos identity not authenticated")
	}
	return identityID, nil
}

func CheckUserNotBanned(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, err := CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}
		ctx, cancel := context.WithTimeout(c.Context(), harukiAPIHelper.StoreCheckTimeout)
		user, err := apiHelper.DBManager.DB.User.Query().
			Where(userSchema.IDEQ(userID)).
			Select(userSchema.FieldBanned, userSchema.FieldBanReason).
			Only(ctx)
		cancel()
		if err != nil {
			if postgresql.IsNotFound(err) {
				return harukiAPIHelper.ErrorUnauthorized(c, "invalid user session")
			}
			harukiLogger.Errorf("Failed to check whether a user is banned: %v", err)
			return harukiAPIHelper.ErrorServiceUnavailable(c, "failed to validate user status")
		}
		if user.Banned {
			banMessage := "Your account has been banned"
			if user.BanReason != nil && *user.BanReason != "" {
				banMessage = "Your account has been banned: " + *user.BanReason
			}
			return harukiAPIHelper.ErrorForbidden(c, banMessage)
		}
		return c.Next()
	}
}

func RequireSelfUserParam(paramName string) fiber.Handler {
	return func(c fiber.Ctx) error {
		authUserID, err := CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}

		targetUserID := strings.TrimSpace(c.Params(paramName))
		if targetUserID == "" {
			return harukiAPIHelper.ErrorBadRequest(c, paramName+" is required")
		}
		if targetUserID != authUserID {
			return harukiAPIHelper.ErrorForbidden(c, "you can only access your own resources")
		}

		return c.Next()
	}
}

func IsCurrentUserEmailVerified(c fiber.Ctx) bool {
	switch value := c.Locals("emailVerified").(type) {
	case bool:
		return value
	case string:
		parsed, err := strconv.ParseBool(strings.TrimSpace(value))
		return err == nil && parsed
	default:
		return false
	}
}

func CurrentUserVerifiedEmail(c fiber.Ctx) string {
	if !IsCurrentUserEmailVerified(c) {
		return ""
	}
	return CurrentUserSessionEmail(c)
}

// CurrentUserSessionEmail is the address of the Kratos session, verified or
// not, or "" when the session does not say.
func CurrentUserSessionEmail(c fiber.Ctx) string {
	email, _ := c.Locals("kratosSessionEmail").(string)
	return strings.TrimSpace(email)
}

func RequireVerifiedEmail() fiber.Handler {
	return func(c fiber.Ctx) error {
		if IsCurrentUserEmailVerified(c) {
			return c.Next()
		}
		return harukiAPIHelper.ErrorForbidden(c, "email must be verified before binding social platform")
	}
}

func RequireAuthenticatedUser(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) []fiber.Handler {
	return []fiber.Handler{
		apiHelper.SessionHandler.VerifySessionToken,
		CheckUserNotBanned(apiHelper),
	}
}

func RequireAuthenticatedSelf(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, paramName string) []fiber.Handler {
	return []fiber.Handler{
		apiHelper.SessionHandler.VerifySessionToken,
		RequireSelfUserParam(paramName),
		CheckUserNotBanned(apiHelper),
	}
}

func RequireAuthenticatedVerifiedSelf(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, paramName string) []fiber.Handler {
	return []fiber.Handler{
		apiHelper.SessionHandler.VerifySessionToken,
		RequireSelfUserParam(paramName),
		CheckUserNotBanned(apiHelper),
		RequireVerifiedEmail(),
	}
}

func RouteHandlers(guards []fiber.Handler, handlers ...fiber.Handler) []any {
	routeHandlers := make([]any, 0, len(guards)+len(handlers))
	for _, guard := range guards {
		routeHandlers = append(routeHandlers, guard)
	}
	for _, handler := range handlers {
		routeHandlers = append(routeHandlers, handler)
	}
	return routeHandlers
}

func splitRouteHandlers(routeHandlers []any) (any, []any) {
	if len(routeHandlers) == 0 {
		return func(c fiber.Ctx) error { return c.Next() }, nil
	}
	return routeHandlers[0], routeHandlers[1:]
}

func RouteHandlerParts(guards []fiber.Handler, handlers ...fiber.Handler) (any, []any) {
	return splitRouteHandlers(RouteHandlers(guards, handlers...))
}

func WriteUserAuditLog(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, action string, result string, targetUserID string, metadata map[string]any) {
	if strings.TrimSpace(targetUserID) == "" {
		if localUserID, ok := c.Locals("userID").(string); ok {
			targetUserID = strings.TrimSpace(localUserID)
		}
	}

	targetType := "user"
	var targetIDPtr *string
	if targetUserID != "" {
		targetID := targetUserID
		targetIDPtr = &targetID
	}

	entry := harukiAPIHelper.BuildSystemLogEntryFromFiber(c, action, result, &targetType, targetIDPtr, metadata)
	if targetUserID != "" && (entry.ActorUserID == nil || strings.TrimSpace(*entry.ActorUserID) == "") {
		entry.ActorUserID = &targetUserID
		role := "user"
		if localRole, ok := c.Locals("userRole").(string); ok {
			trimmedRole := strings.ToLower(strings.TrimSpace(localRole))
			if trimmedRole != "" {
				role = trimmedRole
			}
		}
		entry.ActorRole = &role
		if role == "admin" || role == "super_admin" {
			entry.ActorType = harukiAPIHelper.SystemLogActorTypeAdmin
		} else {
			entry.ActorType = harukiAPIHelper.SystemLogActorTypeUser
		}
	}

	_ = harukiAPIHelper.WriteSystemLog(c.Context(), apiHelper, entry)
}
