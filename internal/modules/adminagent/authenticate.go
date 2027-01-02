package adminagent

import (
	"context"
	"strings"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformAuthHeader "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/authheader"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"

	"github.com/gofiber/fiber/v3"
)

const callerLocal = "adminAgentToken"

// requireToken lets a request pass that shows a token which may be used now. The
// token is all that counts: no session and no identity header is looked at. Every
// refusal is the same answer.
func requireToken(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, tokens *tokenService) fiber.Handler {
	return func(c fiber.Ctx) error {
		token, refused := bearerToken(c.Request().Header.PeekAll(fiber.HeaderAuthorization))
		var row *postgresql.AdminAgentToken
		if refused == "" {
			ctx, cancel := context.WithTimeout(c.Context(), harukiAPIHelper.StoreCheckTimeout)
			defer cancel()
			var err error
			row, refused, err = tokens.authenticate(ctx, token)
			if err != nil {
				harukiLogger.Errorf("Failed to check an agent token: %s", redact.Cause(err))
				return c.Status(fiber.StatusServiceUnavailable).JSON(fiber.Map{"error": "temporarily_unavailable"})
			}
		}
		if refused != "" {
			auditRefusal(c, apiHelper, row, refused, tokens.now())
			c.Set(fiber.HeaderWWWAuthenticate, "Bearer")
			return c.Status(fiber.StatusUnauthorized).JSON(fiber.Map{"error": "unauthorized"})
		}
		actAsOwner(c, row)
		c.Locals(callerLocal, row)
		return c.Next()
	}
}

// bearerToken takes the token from the only Authorization header of a request.
func bearerToken(headers [][]byte) (token, refused string) {
	switch len(headers) {
	case 0:
		return "", refusedNoToken
	case 1:
	default:
		return "", refusedSeveralTokens
	}
	if len(strings.TrimSpace(string(headers[0]))) == 0 {
		return "", refusedNoToken
	}
	token, ok := platformAuthHeader.ExtractBearerToken(string(headers[0]))
	if !ok {
		return "", refusedMalformed
	}
	return token, ""
}
