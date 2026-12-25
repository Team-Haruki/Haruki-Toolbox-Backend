package inheritvault

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"errors"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/inheritvaultkey"
)

// writeKeyWrapScheme makes new keys use scheme for the rest of the test.
func writeKeyWrapScheme(t *testing.T, scheme string) {
	t.Helper()
	before := newKeyWrapScheme
	newKeyWrapScheme = scheme
	t.Cleanup(func() { newKeyWrapScheme = before })
}

// replacePublicKey stores a public key that belongs to another private key.
func (env *storeEnv) replacePublicKey(t *testing.T, userID string) {
	t.Helper()
	other, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	env.store.db.InheritVaultKey.Update().Where(inheritvaultkey.UserIDEQ(userID)).SetPublicKey(other.PublicKey().Bytes()).ExecX(t.Context())
}

func TestEveryOpeningChecksThePublicKey(t *testing.T) {
	for _, scheme := range []string{KeyWrapSchemeV1, KeyWrapSchemeV2} {
		t.Run(scheme, func(t *testing.T) {
			writeKeyWrapScheme(t, scheme)
			env := newStoreEnv(t)
			ctx := t.Context()
			newUser(t, env, "u1", "pw-123456").Close()
			env.replacePublicKey(t, "u1")
			before := env.store.db.InheritVaultKey.Query().OnlyX(ctx)
			for name, open := range map[string]func() (*Unlocked, error){
				"unlock": func() (*Unlocked, error) { return env.store.Unlock(ctx, "u1", []byte("pw-123456")) },
				"rewrap": func() (*Unlocked, error) {
					return env.store.Rewrap(ctx, "u1", []byte("pw-123456"), []byte("pw-654321"))
				},
				"move to a PIN": func() (*Unlocked, error) {
					return env.store.RewrapToPIN(ctx, "u1", []byte("pw-123456"), []byte("pin-12345"))
				},
			} {
				u, err := open()
				// The owner's secret is right, so nothing may call it wrong.
				if u != nil || errors.Is(err, ErrDecrypt) || !errors.Is(err, ErrPublicKey) && !errors.Is(err, ErrMasterKey) {
					t.Errorf("%s: opened = %v, %v", name, u != nil, err)
				}
			}
			after := env.store.db.InheritVaultKey.Query().OnlyX(ctx)
			if !bytes.Equal(after.WrappedPrivateKey, before.WrappedPrivateKey) || after.WrapScheme != before.WrapScheme {
				t.Fatal("a refused key was written again")
			}
		})
	}
}

func TestVerifiedPublicKeyNeedsTheMasterKeysWord(t *testing.T) {
	env := newStoreEnv(t)
	ctx := t.Context()
	if _, _, err := env.store.VerifiedPublicKey(ctx, "u1"); !errors.Is(err, ErrNoKey) {
		t.Fatalf("without a key: %v", err)
	}
	newUser(t, env, "u1", "pw-123456").Close()
	if _, _, err := env.store.VerifiedPublicKey(ctx, "u1"); !errors.Is(err, ErrPublicKey) {
		t.Fatalf("wrap scheme 1: %v", err)
	}
	writeKeyWrapScheme(t, KeyWrapSchemeV2)
	u := newUser(t, env, "u2", "pw-123456")
	defer u.Close()
	public, version, err := env.store.VerifiedPublicKey(ctx, "u2")
	if err != nil || !bytes.Equal(public, u.PublicKey) || version != u.KeyVersion {
		t.Fatalf("wrap scheme 2 = %x, %d, %v", public, version, err)
	}
	env.replacePublicKey(t, "u2")
	if _, _, err := env.store.VerifiedPublicKey(ctx, "u2"); !errors.Is(err, ErrMasterKey) {
		t.Fatalf("replaced public key: %v", err)
	}
	// Calling the row scheme 1 again does not help: that layer has other
	// associated data.
	env.store.db.InheritVaultKey.Update().Where(inheritvaultkey.UserIDEQ("u2")).SetWrapScheme(KeyWrapSchemeV1).ExecX(ctx)
	if _, err := env.store.Unlock(ctx, "u2", []byte("pw-123456")); !errors.Is(err, ErrMasterKey) {
		t.Fatalf("relabelled key: %v", err)
	}
}

// A rollback must find keys it can open, so this release still writes scheme 1.
func TestKeysStayReadableForTheReleaseBefore(t *testing.T) {
	env := newStoreEnv(t)
	ctx := t.Context()
	newUser(t, env, "u1", "pw-123456").Close()
	for _, open := range []func() (*Unlocked, error){
		func() (*Unlocked, error) { return env.store.Unlock(ctx, "u1", []byte("pw-123456")) },
		func() (*Unlocked, error) {
			return env.store.Rewrap(ctx, "u1", []byte("pw-123456"), []byte("pw-654321"))
		},
	} {
		u, err := open()
		if err != nil {
			t.Fatal(err)
		}
		u.Close()
		if row := env.store.db.InheritVaultKey.Query().OnlyX(ctx); row.WrapScheme != KeyWrapSchemeV1 {
			t.Fatalf("wrap scheme = %s", row.WrapScheme)
		}
	}
}

func TestKeysMoveToTheNewWrapSchemeWhenOpened(t *testing.T) {
	env := newStoreEnv(t)
	ctx := t.Context()
	open := map[string]func(string) (*Unlocked, error){
		"u1": func(id string) (*Unlocked, error) { return env.store.Unlock(ctx, id, []byte("pw-123456")) },
		"u2": func(id string) (*Unlocked, error) {
			return env.store.Rewrap(ctx, id, []byte("pw-123456"), []byte("pw-123456"))
		},
	}
	for id := range open {
		u := newUser(t, env, id, "pw-123456")
		putCredential(t, env.store, u, "entry-"+id, "cred")
		u.Close()
	}
	writeKeyWrapScheme(t, KeyWrapSchemeV2)
	for id, open := range open {
		before := env.store.db.InheritVaultKey.Query().Where(inheritvaultkey.UserIDEQ(id)).OnlyX(ctx)
		u, err := open(id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		u.Close()
		row := env.store.db.InheritVaultKey.Query().Where(inheritvaultkey.UserIDEQ(id)).OnlyX(ctx)
		if row.WrapScheme != KeyWrapSchemeV2 || row.KeyVersion != before.KeyVersion || !bytes.Equal(row.PublicKey, before.PublicKey) {
			t.Fatalf("%s: row = %v", id, row)
		}
		if _, _, err := env.store.VerifiedPublicKey(ctx, id); err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		// The secret and the entries are the same as before.
		u, err = env.store.Unlock(ctx, id, []byte("pw-123456"))
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		entry, err := env.store.Get(ctx, id, "entry-"+id)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if got, err := u.OpenCredential(entry); err != nil || string(got) != "cred" {
			t.Fatalf("%s: credential = %q, %v", id, got, err)
		}
		u.Close()
	}
	if err := env.store.CheckMasterKey(ctx); err != nil {
		t.Fatalf("master key check: %v", err)
	}
	other := NewStore(env.openDB(t), env.store.redis, testMaster(t, 2))
	if err := other.CheckMasterKey(context.Background()); !errors.Is(err, ErrMasterKey) {
		t.Fatalf("other master key: %v", err)
	}
}

// An upgrade never overwrites a wrap that another call wrote meanwhile.
func TestUpgradeGivesWayToAnotherChange(t *testing.T) {
	env := newStoreEnv(t)
	ctx := t.Context()
	newUser(t, env, "u1", "pw-123456").Close()
	writeKeyWrapScheme(t, KeyWrapSchemeV2)
	beforeNextKeyUpdate(env.store.db, func() {
		u, err := env.store.Rewrap(ctx, "u1", []byte("pw-123456"), []byte("pw-654321"))
		if err != nil {
			t.Error(err)
			return
		}
		u.Close()
	})
	u, err := env.store.Unlock(ctx, "u1", []byte("pw-123456"))
	if err != nil {
		t.Fatal(err)
	}
	u.Close()
	u, err = env.store.Unlock(ctx, "u1", []byte("pw-654321"))
	if err != nil {
		t.Fatalf("the later password: %v", err)
	}
	u.Close()
}
