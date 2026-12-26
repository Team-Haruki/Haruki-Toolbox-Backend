package api

import (
	"context"
	"errors"
	"fmt"
	"strings"

	platformAuthHeader "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/authheader"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

func (s *SessionHandler) VerifySessionToken(c fiber.Ctx) error {
	authHeader := c.Get("Authorization")
	bearerToken, hasBearerToken := platformAuthHeader.ExtractBearerToken(authHeader)
	kratosHeaderToken := strings.TrimSpace(c.Get(s.KratosSessionHeader))
	cookieHeader := strings.TrimSpace(c.Get("Cookie"))

	// Behind the auth proxy every session comes from the cookie. Without it a
	// token header, which no other site's page can set, may carry the session.
	if s.UsesAuthProxy() || (cookieHeader != "" && !hasBearerToken && kratosHeaderToken == "") {
		if problem := s.checkBrowserMutation(c); problem != nil {
			return Responses.UpdatedDataResponse[string](c, problem.Code, problem.Message, nil)
		}
	}

	applyResolvedUserIdentity := func(userID string, identityID string, displayName *string, emailVerified *bool) error {
		userID = strings.TrimSpace(userID)
		if userID == "" {
			return Responses.UpdatedDataResponse[string](c, fiber.StatusUnauthorized, "invalid user session", nil)
		}
		toolboxUserID := strings.TrimSpace(c.Params("toolbox_user_id"))
		if toolboxUserID != "" && toolboxUserID != userID {
			return Responses.UpdatedDataResponse[string](c, fiber.StatusUnauthorized, "user ID mismatch", nil)
		}
		c.Locals("userID", userID)
		if trimmedIdentityID := strings.TrimSpace(identityID); trimmedIdentityID != "" {
			c.Locals("identityID", trimmedIdentityID)
		}
		if displayName != nil && strings.TrimSpace(*displayName) != "" {
			c.Locals("displayName", strings.TrimSpace(*displayName))
		}
		if emailVerified != nil {
			c.Locals("emailVerified", *emailVerified)
		}
		return c.Next()
	}

	requestCtx, cancel := context.WithTimeout(WithHTTPRequestMetadata(c.Context(), c.Get("User-Agent"), c.IP()), IdentityCheckTimeout)
	defer cancel()
	if proxyUserID, proxyIdentityID, proxyDisplayName, proxyEmailVerified, handled, err := s.verifyAuthProxySession(requestCtx, c); handled {
		if err != nil {
			return respondSessionVerifyError(c, err)
		}
		if sessionHeader := strings.TrimSpace(s.AuthProxySessionHeader); sessionHeader != "" {
			if sessionID := strings.TrimSpace(c.Get(sessionHeader)); sessionID != "" {
				c.Locals("authProxySessionID", sessionID)
				c.Locals("kratosSessionID", sessionID)
			}
		}
		c.Locals(browserSessionAssuranceKey{}, strings.TrimSpace(c.Get("X-Auth-Proxy-Session-Aal")))
		return applyResolvedUserIdentity(proxyUserID, proxyIdentityID, proxyDisplayName, proxyEmailVerified)
	}
	if s.UsesAuthProxy() {
		return Responses.UpdatedDataResponse[string](c, fiber.StatusUnauthorized, "missing auth proxy identity", nil)
	}

	if !hasBearerToken && kratosHeaderToken == "" && cookieHeader == "" {
		return Responses.UpdatedDataResponse[string](c, fiber.StatusUnauthorized, "missing token", nil)
	}

	if !s.hasKratosProviderConfigured() {
		return respondSessionVerifyError(c, fmt.Errorf("%w: kratos public url is not configured", errIdentityProviderUnavailable))
	}
	kratosToken := firstNonEmpty(kratosHeaderToken, bearerToken)
	resolved, err := s.resolveKratosSession(requestCtx, kratosToken, cookieHeader)
	if err != nil {
		return respondSessionVerifyError(c, err)
	}
	c.Locals("kratosSessionID", resolved.SessionID)
	c.Locals(browserSessionAssuranceKey{}, resolved.AssuranceLevel)
	c.Locals("kratosSessionEmail", resolved.Email)
	return applyResolvedUserIdentity(resolved.UserID, resolved.IdentityID, resolved.DisplayName, resolved.EmailVerified)
}

type browserSessionAssuranceKey struct{}

// RequireBrowserAAL2 only accepts assurance carried by a verified session.
func RequireBrowserAAL2(c fiber.Ctx) error {
	if c.Locals(browserSessionAssuranceKey{}) != "aal2" {
		return ErrorForbidden(c, "administrator access requires two-factor authentication")
	}
	return c.Next()
}

func respondSessionVerifyError(c fiber.Ctx, err error) error {
	switch {
	case errors.Is(err, errIdentityProviderUnavailable):
		harukiLogger.Errorf("Identity provider unavailable: %v", err)
		return Responses.UpdatedDataResponse[string](c, fiber.StatusServiceUnavailable, "identity provider unavailable", nil)
	case errors.Is(err, errUserStoreUnavailable):
		harukiLogger.Errorf("User store unavailable: %v", err)
		return Responses.UpdatedDataResponse[string](c, fiber.StatusServiceUnavailable, "user store unavailable", nil)
	case errors.Is(err, errAccountNotLinked):
		// The address is verified, so its owner may know that it has an account.
		return ErrorForbidden(c, "an account with this email address exists but is not linked to this sign-in, please contact an administrator")
	case errors.Is(err, errKratosIdentityUnmapped):
		return Responses.UpdatedDataResponse[string](c, fiber.StatusUnauthorized, "invalid user session", nil)
	default:
		return Responses.UpdatedDataResponse[string](c, fiber.StatusUnauthorized, "invalid token", nil)
	}
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
