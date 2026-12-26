package userprivateapi

import (
	"crypto/subtle"
	"errors"
	"strings"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	harukiApiHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/gofiber/fiber/v3"
)

func ValidateUserPermission(apiHelper *harukiApiHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		if apiHelper == nil {
			return harukiApiHelper.ErrorInternal(c, errors.New("the route has no dependencies"), "private api is not configured")
		}
		authorization := c.Get(fiber.HeaderAuthorization)
		if len(authorization) > 4096 || strings.TrimSpace(authorization) == "" {
			return harukiApiHelper.ErrorUnauthorized(c, "unauthorized token")
		}
		snapshot, err := apiHelper.CurrentRuntimeConfigForAuthentication(c.Context())
		if err != nil {
			return harukiApiHelper.ErrorInternal(c, err, "private api authentication unavailable")
		}
		expectedToken, requiredAgentKeyword := snapshot.PrivateAPIToken, snapshot.PrivateAPIUserAgent
		if strings.TrimSpace(expectedToken) == "" || config.IsExampleCredential(expectedToken) {
			return harukiApiHelper.ErrorInternal(c, errors.New("the token is not configured"), "private api is not configured")
		}
		userAgent := c.Get("User-Agent")
		if subtle.ConstantTimeCompare([]byte(authorization), []byte(expectedToken)) != 1 {
			return harukiApiHelper.ErrorUnauthorized(c, "unauthorized token")
		}
		if requiredAgentKeyword != "" && !harukiApiHelper.StringContains(userAgent, requiredAgentKeyword) {
			return harukiApiHelper.ErrorUnauthorized(c, "unauthorized user agent")
		}
		c.Locals(snapshotLocal{}, snapshot)
		return c.Next()
	}
}
