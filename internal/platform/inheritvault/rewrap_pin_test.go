package inheritvault

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"

	"entgo.io/ent"
)

// beforeNextKeyUpdate runs fn once, between the read and the write of the
// next key update.
func beforeNextKeyUpdate(db *postgresql.Client, fn func()) {
	var armed atomic.Bool
	armed.Store(true)
	db.InheritVaultKey.Use(func(next postgresql.Mutator) postgresql.Mutator {
		return postgresql.MutateFunc(func(ctx context.Context, m postgresql.Mutation) (postgresql.Value, error) {
			if m.Op().Is(ent.OpUpdate) && armed.CompareAndSwap(true, false) {
				fn()
			}
			return next.Mutate(ctx, m)
		})
	})
}

// Moving a key to a PIN changes the wrap and the secret kind together and
// keeps the key pair, so entries stored before stay readable.
func TestRewrapToPIN(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	if _, err := env.store.RewrapToPIN(ctx, "u1", []byte("pw-123456"), []byte("pin-12345678")); !errors.Is(err, ErrNoKey) {
		t.Fatalf("without a key: %v", err)
	}
	before := newUser(t, env, "u1", "pw-123456")
	putCredential(t, env.store, before, "e1", "cred-1")
	env.now = env.now.Add(time.Hour)

	if _, err := env.store.RewrapToPIN(ctx, "u1", []byte("pw-wrong1"), []byte("pin-12345678")); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("wrong old password: %v", err)
	}
	if info, err := env.store.KeyInfo(ctx, "u1"); err != nil || info.SecretKind != SecretKindPassword {
		t.Fatalf("key after a wrong old password = %+v, %v", info, err)
	}

	u, err := env.store.RewrapToPIN(ctx, "u1", []byte("pw-123456"), []byte("pin-12345678"))
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	if u.SecretKind != SecretKindPIN || u.KeyVersion != before.KeyVersion || !bytes.Equal(u.PublicKey, before.PublicKey) {
		t.Fatalf("Unlocked = %+v", u)
	}
	info, err := env.store.KeyInfo(ctx, "u1")
	if err != nil || info.SecretKind != SecretKindPIN || info.KeyVersion != before.KeyVersion || !info.UpdatedAt.Equal(env.now) {
		t.Fatalf("KeyInfo = %+v, %v", info, err)
	}
	opened, err := env.store.Unlock(ctx, "u1", []byte("pin-12345678"))
	if err != nil {
		t.Fatalf("unlock with the PIN: %v", err)
	}
	defer opened.Close()
	e, err := env.store.Get(ctx, "u1", "e1")
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]*Unlocked{"returned": u, "reopened": opened} {
		if cred, err := key.OpenCredential(e); err != nil || string(cred) != "cred-1" {
			t.Fatalf("%s key: old entry = %q, %v", name, cred, err)
		}
	}
	if _, err := env.store.Unlock(ctx, "u1", []byte("pw-123456")); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("the old password still opens the key: %v", err)
	}
	// A repeated or late request must not replace the PIN, not even with the
	// secret that opens the key.
	for _, secret := range []string{"pw-123456", "pin-12345678"} {
		if _, err := env.store.RewrapToPIN(ctx, "u1", []byte(secret), []byte("pin-87654321")); !errors.Is(err, ErrNoKey) {
			t.Fatalf("second move with %q: %v", secret, err)
		}
	}
	// Rewrap carries over a password only. It must not put one on a PIN key,
	// not even when the PIN is what it was given as the old password.
	if _, err := env.store.Rewrap(ctx, "u1", []byte("pin-12345678"), []byte("pw-changed")); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Rewrap of a PIN key: %v", err)
	}
	last, err := env.store.Unlock(ctx, "u1", []byte("pin-12345678"))
	if err != nil || last.SecretKind != SecretKindPIN {
		t.Fatalf("PIN after the refused calls = %+v, %v", last, err)
	}
	last.Close()
}

// A move that fails before or at the write leaves the password based key as
// it was.
func TestRewrapToPINFailuresKeepThePasswordKey(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	newUser(t, env, "u1", "pw-123456")
	fail := failKeyOps(env.store.db, ent.OpUpdate)
	fail.Store(true)
	if _, err := env.store.RewrapToPIN(ctx, "u1", []byte("pw-123456"), []byte("pin-12345678")); !errors.Is(err, errInjected) {
		t.Fatalf("database error: %v", err)
	}
	fail.Store(false)
	if _, err := env.store.RewrapToPIN(ctx, "u1", []byte("pw-123456"), nil); err == nil {
		t.Fatal("an empty PIN was accepted")
	}
	if info, err := env.store.KeyInfo(ctx, "u1"); err != nil || info.SecretKind != SecretKindPassword {
		t.Fatalf("KeyInfo = %+v, %v", info, err)
	}
	u, err := env.store.Unlock(ctx, "u1", []byte("pw-123456"))
	if err != nil {
		t.Fatalf("old password after failed moves: %v", err)
	}
	u.Close()
}

// Two tabs change the key at once, by a move to a PIN or by carrying over a
// changed password: the first write wins, and wrap and kind always belong
// together.
func TestRewrapRaces(t *testing.T) {
	ctx := context.Background()
	toPIN := func(pin string) func(*Store) (*Unlocked, error) {
		return func(s *Store) (*Unlocked, error) {
			return s.RewrapToPIN(ctx, "u1", []byte("pw-123456"), []byte(pin))
		}
	}
	toPassword := func(password string) func(*Store) (*Unlocked, error) {
		return func(s *Store) (*Unlocked, error) {
			return s.Rewrap(ctx, "u1", []byte("pw-123456"), []byte(password))
		}
	}
	for name, tc := range map[string]struct {
		first, second func(*Store) (*Unlocked, error)
		secret, kind  string
	}{
		"two PINs":            {toPIN("pin-first1"), toPIN("pin-second"), "pin-first1", SecretKindPIN},
		"two passwords":       {toPassword("pw-first1"), toPassword("pw-second"), "pw-first1", SecretKindPassword},
		"password before PIN": {toPassword("pw-changed"), toPIN("pin-second"), "pw-changed", SecretKindPassword},
		"PIN before password": {toPIN("pin-first1"), toPassword("pw-changed"), "pin-first1", SecretKindPIN},
	} {
		t.Run(name, func(t *testing.T) {
			env := newStoreEnv(t)
			newUser(t, env, "u1", "pw-123456")
			beforeNextKeyUpdate(env.store.db, func() {
				u, err := tc.first(env.store)
				if err != nil {
					t.Errorf("first: %v", err)
				}
				u.Close()
			})
			if _, err := tc.second(env.store); !errors.Is(err, ErrNoKey) {
				t.Fatalf("second = %v, want ErrNoKey", err)
			}
			info, err := env.store.KeyInfo(ctx, "u1")
			if err != nil || info.SecretKind != tc.kind {
				t.Fatalf("KeyInfo = %+v, %v", info, err)
			}
			u, err := env.store.Unlock(ctx, "u1", []byte(tc.secret))
			if err != nil {
				t.Fatalf("the winner's secret does not open the key: %v", err)
			}
			u.Close()
		})
	}
}

// Once a change of the key is stored the call must succeed: a caller that
// gets an error would not write the system log entry of the change. Here no
// key derivation is admitted any more from the moment the row is written.
func TestKeyChangesSucceedOnceStored(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		hasKey       bool
		change       func(*Store) (*Unlocked, error)
		secret, kind string
	}{
		"CreateKey": {false, func(s *Store) (*Unlocked, error) {
			return s.CreateKey(ctx, "u1", SecretKindPIN, []byte("pin-12345678"))
		}, "pin-12345678", SecretKindPIN},
		"Rewrap": {true, func(s *Store) (*Unlocked, error) {
			return s.Rewrap(ctx, "u1", []byte("pw-123456"), []byte("pw-changed"))
		}, "pw-changed", SecretKindPassword},
		"RewrapToPIN": {true, func(s *Store) (*Unlocked, error) {
			return s.RewrapToPIN(ctx, "u1", []byte("pw-123456"), []byte("pin-12345678"))
		}, "pin-12345678", SecretKindPIN},
	} {
		t.Run(name, func(t *testing.T) {
			env := newStoreEnv(t)
			if tc.hasKey {
				newUser(t, env, "u1", "pw-123456")
			}
			busy := 0
			env.store.db.InheritVaultKey.Use(func(next postgresql.Mutator) postgresql.Mutator {
				return postgresql.MutateFunc(func(ctx context.Context, m postgresql.Mutation) (postgresql.Value, error) {
					v, err := next.Mutate(ctx, m)
					for ; busy < cap(kdfWaiters); busy++ {
						kdfWaiters <- struct{}{}
					}
					return v, err
				})
			})
			u, err := tc.change(env.store)
			stored := busy > 0
			for ; busy > 0; busy-- {
				<-kdfWaiters
			}
			if err != nil || !stored {
				t.Fatalf("change = %v (stored %v)", err, stored)
			}
			defer u.Close()

			// What the call returned is the stored key, ready for use.
			again, err := env.store.Unlock(ctx, "u1", []byte(tc.secret))
			if err != nil {
				t.Fatal(err)
			}
			defer again.Close()
			if u.UserID != "u1" || u.SecretKind != tc.kind || again.SecretKind != tc.kind || u.KeyVersion != again.KeyVersion || !bytes.Equal(u.PublicKey, again.PublicKey) {
				t.Fatalf("returned %+v, stored %+v", u, again)
			}
			putCredential(t, env.store, u, "e1", "cred-1")
			e, err := env.store.Get(ctx, "u1", "e1")
			if err != nil {
				t.Fatal(err)
			}
			if cred, err := u.OpenCredential(e); err != nil || string(cred) != "cred-1" {
				t.Fatalf("entry opened with the returned key = %q, %v", cred, err)
			}
		})
	}
}
