package upload

import (
	"context"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/inheritvault"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
)

// pinFormat reports the PIN format of unlockInput. A request with a password
// keeps its earlier meaning, so clients that only know the password are not
// affected.
func (in unlockInput) pinFormat() bool { return in.VaultPIN != "" && in.Password == "" }

// movesToPIN reports whether in moves a key of the given kind to a PIN.
func (in unlockInput) movesToPIN(kind string) bool {
	return kind == inheritvault.SecretKindPassword && in.pinFormat() && in.PreviousPassword != ""
}

// newKeySecret checks what a new key is made with and returns its kind and
// secret. The kind is what the identity has, and with create_key the PIN next
// to it. An identity with a password proves that password in either case: a
// session alone must not decide what opens the vault. Without create_key the
// PIN may be meant for a key that was reset meanwhile, typed once and never
// confirmed.
func (s *inheritService) newKeySecret(ctx context.Context, meta requestMeta, in unlockInput) (kind, secret string, p *apiProblem) {
	kind, p = s.secretKindFor(ctx, meta)
	if p != nil {
		return "", "", p
	}
	pin := ""
	if kind == inheritvault.SecretKindPassword && in.CreateKey && in.VaultPIN != "" {
		// First, so that a PIN that cannot be used costs no login.
		if pin, p = s.checkSecret(ctx, meta, inheritvault.SecretKindPIN, in); p != nil {
			return "", "", p
		}
	}
	secret, p = s.checkSecret(ctx, meta, kind, in)
	if p != nil {
		return "", "", p
	}
	if pin != "" {
		return inheritvault.SecretKindPIN, pin, nil
	}
	return kind, secret, nil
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
	s.logKeyChange(meta, "inherit.vault.key.rewrap", map[string]any{"secret_kind": inheritvault.SecretKindPIN, "previous_secret_kind": inheritvault.SecretKindPassword}, err)
	if err == nil {
		s.mailOwner(meta, mailtemplate.InheritVaultKeyMovedToPIN(s.keyChange(meta, inheritvault.SecretKindPIN)))
	}
	return u, err
}
