package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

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
	kinds, _, err := s.readKratosSignInMethods(ctx, identityID)
	return kinds, err
}

// KratosSignIn is how somebody signs in, as far as support has to know it.
type KratosSignIn struct {
	// Methods are those of KratosSignInMethods.
	Methods []string
	// Providers are the names of the linked oidc providers, sorted.
	Providers []string
	// EmailVerified is nil when Kratos has no record of the address.
	EmailVerified *bool
}

// KratosSignIn returns the sign-in methods of the identity, and whether its
// address is verified, from one answer of Kratos.
func (s *SessionHandler) KratosSignIn(ctx context.Context, identityID string) (*KratosSignIn, error) {
	kinds, answer, err := s.readKratosSignInMethods(ctx, identityID)
	if err != nil {
		return nil, err
	}
	var identity struct {
		kratosIdentityRecord
		Credentials struct {
			// An identifier is the name of the provider, a colon and the ID that
			// the person has there.
			OIDC struct {
				Identifiers []string `json:"identifiers"`
			} `json:"oidc"`
		} `json:"credentials"`
	}
	if json.Unmarshal(answer, &identity) != nil {
		return nil, fmt.Errorf("%w: the identity cannot be read", errIdentityProviderUnavailable)
	}
	providers := make([]string, 0, len(identity.Credentials.OIDC.Identifiers))
	for _, identifier := range identity.Credentials.OIDC.Identifiers {
		if provider, _, ok := strings.Cut(identifier, ":"); ok {
			providers = append(providers, provider)
		}
	}
	slices.Sort(providers)
	return &KratosSignIn{
		Methods:       kinds,
		Providers:     slices.Compact(providers),
		EmailVerified: extractKratosIdentityEmailVerification(identity.kratosIdentityRecord),
	}, nil
}

// readKratosSignInMethods also returns the whole answer, which holds the hash of
// the password: it must not leave this file.
func (s *SessionHandler) readKratosSignInMethods(ctx context.Context, identityID string) (kinds []string, answer []byte, err error) {
	identityID = strings.TrimSpace(identityID)
	if identityID == "" {
		return nil, nil, fmt.Errorf("%w: empty identity id", errKratosInvalidInput)
	}
	answer, err = s.requestKratosAdmin(ctx, http.MethodGet, "/admin/identities/"+url.PathEscape(identityID)+"?include_credential="+kratosPassword+"&include_credential="+kratosSecurityKey, http.StatusOK, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("get the sign-in methods: %w", err)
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
		return nil, nil, fmt.Errorf("%w: the sign-in methods cannot be read", errIdentityProviderUnavailable)
	}
	kinds = make([]string, 0, len(identity.Credentials))
	for kind, entry := range identity.Credentials {
		if kind == kratosPassword || kind == kratosSecurityKey {
			if entry.Config == nil {
				return nil, nil, fmt.Errorf("%w: the %s entry has no content", errIdentityProviderUnavailable, kind)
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
	return kinds, answer, nil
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
