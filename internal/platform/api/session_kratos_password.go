package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	json "encoding/json/v2"

	"golang.org/x/crypto/bcrypt"
)

// isSet is true for a JSON text that is not empty. It is the only thing that is
// kept of the text.
type isSet bool

func (s *isSet) UnmarshalJSON(raw []byte) error {
	if len(raw) < 2 || raw[0] != '"' {
		return errors.New("not a text")
	}
	*s = len(raw) > len(`""`)
	return nil
}

// KratosIdentityHasPassword reports whether the identity can log in with a
// password. Identities created through social sign-in (OIDC) or a passkey have
// none until the owner adds one in their settings. Kratos keeps a password
// entry for them all the same, to remember the address, so only the content of
// the entry tells. If that cannot be read, the answer is an error: not knowing
// is not the same as having none.
func (s *SessionHandler) KratosIdentityHasPassword(ctx context.Context, identityID string) (bool, error) {
	identityID = strings.TrimSpace(identityID)
	if identityID == "" {
		return false, fmt.Errorf("%w: empty identity id", errKratosInvalidInput)
	}
	answer, err := s.requestKratosAdmin(ctx, http.MethodGet, "/admin/identities/"+url.PathEscape(identityID)+"?include_credential=password", http.StatusOK, nil)
	if err != nil {
		return false, fmt.Errorf("get the password entry: %w", err)
	}
	var identity struct {
		ID          string `json:"id"`
		Credentials struct {
			Password *struct {
				Config *struct {
					Hash isSet `json:"hashed_password"`
					// The hash is somewhere else, and Kratos asks there.
					Elsewhere bool `json:"use_password_migration_hook"`
				} `json:"config"`
			} `json:"password"`
		} `json:"credentials"`
	}
	// The error of the decoder can quote the answer, so it is not passed on.
	if json.Unmarshal(answer, &identity) != nil || !strings.EqualFold(identity.ID, identityID) {
		return false, fmt.Errorf("%w: the password entry cannot be read", errIdentityProviderUnavailable)
	}
	entry := identity.Credentials.Password
	if entry == nil {
		return false, nil
	}
	if entry.Config == nil {
		return false, fmt.Errorf("%w: the password entry has no content", errIdentityProviderUnavailable)
	}
	return bool(entry.Config.Hash) || entry.Config.Elsewhere, nil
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
