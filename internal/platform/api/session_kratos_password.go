package api

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

// KratosIdentityHasPassword reports whether the identity can log in with a
// password. Identities created through social sign-in (OIDC) or a passkey have
// none until the owner adds one in their settings.
func (s *SessionHandler) KratosIdentityHasPassword(ctx context.Context, identityID string) (bool, error) {
	kinds, err := s.KratosSignInMethods(ctx, identityID)
	return slices.Contains(kinds, kratosPassword), err
}

// kratosPasswordCost is the cost of the hashes that Kratos makes itself: that of
// hashers.bcrypt.cost in external/kratos/kratos.yml, but never less than 12.
const kratosPasswordCost = 12

// UpdateKratosPasswordByIdentityID makes newPassword the only password of the
// identity. An identity without one gets it. The whole content of the password
// entry is replaced, and the other ways to sign in stay as they are. Kratos
// stores a patched entry as it is sent, so the hash is made here.
func (s *SessionHandler) UpdateKratosPasswordByIdentityID(ctx context.Context, identityID string, newPassword string) error {
	identityID = strings.TrimSpace(identityID)
	if identityID == "" {
		return fmt.Errorf("%w: empty identity id", errKratosInvalidInput)
	}
	if strings.TrimSpace(newPassword) == "" {
		return fmt.Errorf("%w: empty password", errKratosInvalidInput)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(newPassword), kratosPasswordCost)
	if err != nil {
		// Only a password of more than 72 bytes, which bcrypt does not take.
		return fmt.Errorf("%w: hash the password: %v", errKratosInvalidInput, err)
	}
	if _, err := s.requestKratosAdmin(ctx, http.MethodPatch, "/admin/identities/"+url.PathEscape(identityID), http.StatusOK, []map[string]any{
		{"op": "replace", "path": "/credentials/password/config", "value": map[string]string{"hashed_password": string(hash)}},
	}); err != nil {
		return fmt.Errorf("set the password: %w", err)
	}
	return nil
}
