package upload

import (
	"context"
	"errors"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/inheritvault"
)

// pinFormat reports the PIN format of unlockInput. A request with a password
// keeps its earlier meaning, so clients that only know the password are not
// affected.
func (in unlockInput) pinFormat() bool { return in.VaultPIN != "" && in.Password == "" }

// movesToPIN reports whether in moves a key of the given kind to a PIN.
func (in unlockInput) movesToPIN(kind string) bool {
	return kind == inheritvault.SecretKindPassword && in.pinFormat() && in.PreviousPassword != ""
}

// newKeyKind picks the secret a new key is wrapped with: the PIN when the
// request says that it was chosen for that, whatever the identity has,
// otherwise what the identity has. Without create_key the PIN may be meant for
// a key that was reset meanwhile, typed once and never confirmed.
func (s *inheritService) newKeyKind(ctx context.Context, meta requestMeta, in unlockInput) (string, *apiProblem) {
	if in.pinFormat() && in.CreateKey {
		return inheritvault.SecretKindPIN, nil
	}
	return s.secretKindFor(ctx, meta)
}

// moveKeyToPIN opens a password based key with oldPassword and protects it
// with pin from then on. Kratos is not asked: opening the key proves that the
// owner knows the password it was protected with, which is not the current one
// if it changed since. The same request can be repeated: once the key is PIN
// based, the PIN alone decides.
func (s *inheritService) moveKeyToPIN(ctx context.Context, meta requestMeta, oldPassword, pin string) (*inheritvault.Unlocked, error) {
	oldSecret, newSecret := []byte(oldPassword), []byte(pin)
	defer clear(oldSecret)
	defer clear(newSecret)
	u, err := s.vault.RewrapToPIN(ctx, meta.UserID, oldSecret, newSecret)
	details := map[string]any{"secret_kind": inheritvault.SecretKindPIN, "previous_secret_kind": inheritvault.SecretKindPassword}
	switch {
	case err == nil:
		s.writeAudit(meta, "inherit.vault.key.rewrap", "success", meta.UserID, details)
	case errors.Is(err, inheritvault.ErrDecrypt), errors.Is(err, inheritvault.ErrNoKey),
		errors.Is(err, inheritvault.ErrKDFBusy), errors.Is(err, inheritvault.ErrMasterKey):
		// Refused before anything was stored.
	default:
		// The database may have stored the change and only its answer got
		// lost, so this can be the only trace of it.
		details["reason"] = errInternal.Code
		s.writeAudit(meta, "inherit.vault.key.rewrap", "failure", meta.UserID, details)
	}
	return u, err
}
