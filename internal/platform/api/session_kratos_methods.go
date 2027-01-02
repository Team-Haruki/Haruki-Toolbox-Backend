package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	json "encoding/json/v2"
)

const (
	kratosPassword    = "password"
	kratosSecurityKey = "webauthn"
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

// KratosSignInMethods returns the kinds of sign-in methods that the identity
// has, in the words of Kratos and sorted: oidc for every linked provider,
// passkey, password, totp and so on. Kratos keeps a password entry and one for
// security keys for every identity with an address, to remember the address, and
// makes them again when they are removed. So only the content of these entries
// tells whether there is a password or a key. If that cannot be read, the answer
// is an error: not knowing is not the same as having none.
func (s *SessionHandler) KratosSignInMethods(ctx context.Context, identityID string) ([]string, error) {
	identityID = strings.TrimSpace(identityID)
	if identityID == "" {
		return nil, fmt.Errorf("%w: empty identity id", errKratosInvalidInput)
	}
	answer, err := s.requestKratosAdmin(ctx, http.MethodGet, "/admin/identities/"+url.PathEscape(identityID)+"?include_credential="+kratosPassword+"&include_credential="+kratosSecurityKey, http.StatusOK, nil)
	if err != nil {
		return nil, fmt.Errorf("get the sign-in methods: %w", err)
	}
	var identity struct {
		ID          string `json:"id"`
		Credentials map[string]struct {
			Config *struct {
				Hash isSet `json:"hashed_password"`
				// The hash is somewhere else, and Kratos asks there.
				Elsewhere bool `json:"use_password_migration_hook"`
				// Only the number of keys is kept.
				Keys []struct{} `json:"credentials"`
			} `json:"config"`
		} `json:"credentials"`
	}
	// The error of the decoder can quote the answer, so it is not passed on.
	if json.Unmarshal(answer, &identity) != nil || !strings.EqualFold(identity.ID, identityID) {
		return nil, fmt.Errorf("%w: the sign-in methods cannot be read", errIdentityProviderUnavailable)
	}
	kinds := make([]string, 0, len(identity.Credentials))
	for kind, entry := range identity.Credentials {
		if kind == kratosPassword || kind == kratosSecurityKey {
			if entry.Config == nil {
				return nil, fmt.Errorf("%w: the %s entry has no content", errIdentityProviderUnavailable, kind)
			}
			inUse := bool(entry.Config.Hash) || entry.Config.Elsewhere
			if kind == kratosSecurityKey {
				inUse = len(entry.Config.Keys) > 0
			}
			if !inUse {
				continue
			}
		}
		kinds = append(kinds, kind)
	}
	slices.Sort(kinds)
	return kinds, nil
}

// KratosCredentialChanges returns, by type, when the credentials of an identity
// were last added or changed. Signing in does not count as a change, but for
// recovery codes: Kratos rewrites those with every use.
func (s *SessionHandler) KratosCredentialChanges(ctx context.Context, identityID string) (map[string]time.Time, error) {
	identityID = strings.TrimSpace(identityID)
	if identityID == "" {
		return nil, fmt.Errorf("%w: empty identity id", errKratosInvalidInput)
	}
	answer, err := s.requestKratosAdmin(ctx, http.MethodGet, "/admin/identities/"+url.PathEscape(identityID), http.StatusOK, nil)
	if err != nil {
		return nil, fmt.Errorf("get the changes of the credentials: %w", err)
	}
	var identity struct {
		Credentials map[string]struct {
			UpdatedAt *time.Time `json:"updated_at"`
		} `json:"credentials"`
	}
	// The error of the decoder can quote the answer, so it is not passed on.
	if json.Unmarshal(answer, &identity) != nil {
		return nil, fmt.Errorf("%w: the changes of the credentials cannot be read", errIdentityProviderUnavailable)
	}
	changes := make(map[string]time.Time, len(identity.Credentials))
	for method, credential := range identity.Credentials {
		if credential.UpdatedAt != nil {
			changes[method] = *credential.UpdatedAt
		}
	}
	return changes, nil
}

// KratosIdentityHasSecondFactor reports whether the identity can reach the second
// level of authentication, which the admin pages ask for.
func (s *SessionHandler) KratosIdentityHasSecondFactor(ctx context.Context, identityID string) (bool, error) {
	kinds, err := s.KratosSignInMethods(ctx, identityID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(kinds, func(kind string) bool {
		return kind == "totp" || kind == kratosSecurityKey || kind == "lookup_secret"
	}), nil
}

// RemoveKratosSignInMethods takes these kinds of sign-in methods away from the
// identity, all of them or, with an error, none. Sessions stay. Kratos deletes
// not every kind on its own, and never the last one, but a patch can.
func (s *SessionHandler) RemoveKratosSignInMethods(ctx context.Context, identityID string, kinds []string) error {
	identityID = strings.TrimSpace(identityID)
	if identityID == "" || len(kinds) == 0 {
		return fmt.Errorf("%w: no identity or nothing to remove", errKratosInvalidInput)
	}
	operations := make([]map[string]string, 0, len(kinds))
	for _, kind := range kinds {
		operations = append(operations, map[string]string{"op": "remove", "path": "/credentials/" + kind})
	}
	if err := s.patchKratosIdentity(ctx, identityID, operations); err != nil {
		return fmt.Errorf("remove sign-in methods: %w", err)
	}
	return nil
}
