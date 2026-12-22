package api

import (
	"context"
	"crypto/subtle"
	"fmt"
	"strconv"
	"strings"

	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"

	"github.com/gofiber/fiber/v3"
)

// AuthProxyTrustedValueMatches reports whether the provided trusted-header value
// matches the configured auth-proxy secret, or the one it is replacing, using
// constant-time comparisons. This secret is the sole gate on trusted-header
// identity forging, so the check must not leak timing information about how many
// leading bytes matched. Without a current secret nothing matches.
func (s *SessionHandler) AuthProxyTrustedValueMatches(provided string) bool {
	current := strings.TrimSpace(s.AuthProxyTrustedValue)
	if current == "" {
		return false
	}
	value := []byte(strings.TrimSpace(provided))
	matches := subtle.ConstantTimeCompare(value, []byte(current))
	if previous := strings.TrimSpace(s.AuthProxyPreviousTrustedValue); previous != "" {
		matches |= subtle.ConstantTimeCompare(value, []byte(previous))
	}
	return matches == 1
}

func parseAuthProxyBooleanHeader(raw string) *bool {
	value := strings.TrimSpace(raw)
	if value == "" {
		return nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return nil
	}
	return &parsed
}

func (s *SessionHandler) verifyAuthProxySession(ctx context.Context, c fiber.Ctx) (string, string, *string, *bool, bool, error) {
	if !s.UsesAuthProxy() {
		return "", "", nil, nil, false, nil
	}
	if !s.AuthProxyTrustedValueMatches(c.Get(s.AuthProxyTrustedHeader)) {
		return "", "", nil, nil, false, nil
	}

	identityID := strings.TrimSpace(c.Get(s.AuthProxySubjectHeader))
	displayName := strings.TrimSpace(c.Get(s.AuthProxyNameHeader))
	var displayNamePtr *string
	if displayName != "" {
		displayNamePtr = &displayName
	}
	email := platformIdentity.NormalizeEmail(c.Get(s.AuthProxyEmailHeader))
	emailVerified := parseAuthProxyBooleanHeader(c.Get(s.AuthProxyEmailVerifiedHeader))

	// Identity MUST be derived from the Oathkeeper-vouched subject header, never
	// from a client-supplied user-id header. Oathkeeper's header mutator injects
	// X-Kratos-Identity-Id but does not set or strip X-User-Id, so a client could
	// otherwise forge X-User-Id and impersonate any user once the (proxy-injected)
	// secret check passes.
	if identityID == "" {
		return "", "", displayNamePtr, emailVerified, true, fmt.Errorf("%w: missing auth proxy subject header", errSessionUnauthorized)
	}
	userID, profile, err := s.resolveKratosIdentityWithProfile(ctx, identityID, email, emailVerified != nil && *emailVerified)
	if err != nil {
		return "", "", displayNamePtr, emailVerified, true, err
	}
	// If a (non-vouched) X-User-Id is present, it must agree with the identity
	// resolution; a mismatch is a tampering attempt and is rejected.
	if claimed := strings.TrimSpace(c.Get(s.AuthProxyUserIDHeader)); claimed != "" && claimed != userID {
		return "", "", displayNamePtr, emailVerified, true, fmt.Errorf("%w: auth proxy user id header mismatch", errSessionUnauthorized)
	}
	s.syncResolvedUserProfile(ctx, userID, identityID, verifiedAddress(email, emailVerified), displayNamePtr, profile)
	c.Locals("kratosSessionEmail", email)
	return userID, identityID, displayNamePtr, emailVerified, true, nil
}
