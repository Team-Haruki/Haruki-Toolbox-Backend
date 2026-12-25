package inheritvault

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/inheritvaultkey"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"entgo.io/ent"
	"github.com/google/uuid"
	"github.com/redis/go-redis/v9"
)

var errInjected = errors.New("injected failure")

// brokenDB returns a client whose every query fails, standing in for a
// PostgreSQL outage.
func (env *storeEnv) brokenDB(t *testing.T) *postgresql.Client {
	t.Helper()
	db := env.openDB(t)
	_ = db.Close()
	return db
}

// withDBDown runs fn with the store's database unreachable.
func (env *storeEnv) withDBDown(t *testing.T, fn func()) {
	t.Helper()
	healthy := env.store.db
	env.store.db = env.brokenDB(t)
	defer func() { env.store.db = healthy }()
	fn()
}

// failEntryOps makes InheritVaultEntry mutations of kind op fail while the
// returned switch is on.
func failEntryOps(db *postgresql.Client, op ent.Op) *atomic.Bool {
	on := new(atomic.Bool)
	db.InheritVaultEntry.Use(func(next postgresql.Mutator) postgresql.Mutator {
		return postgresql.MutateFunc(func(ctx context.Context, m postgresql.Mutation) (postgresql.Value, error) {
			if on.Load() && m.Op().Is(op) {
				return nil, errInjected
			}
			return next.Mutate(ctx, m)
		})
	})
	return on
}

// failKeyOps is failEntryOps for InheritVaultKey.
func failKeyOps(db *postgresql.Client, op ent.Op) *atomic.Bool {
	on := new(atomic.Bool)
	db.InheritVaultKey.Use(func(next postgresql.Mutator) postgresql.Mutator {
		return postgresql.MutateFunc(func(ctx context.Context, m postgresql.Mutation) (postgresql.Value, error) {
			if on.Load() && m.Op().Is(op) {
				return nil, errInjected
			}
			return next.Mutate(ctx, m)
		})
	})
	return on
}

// failTxPipelines makes every Redis MULTI/EXEC (and pipeline) fail while on.
type failTxPipelines struct{ on atomic.Bool }

func (f *failTxPipelines) DialHook(next redis.DialHook) redis.DialHook          { return next }
func (f *failTxPipelines) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }
func (f *failTxPipelines) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if f.on.Load() {
			return errInjected
		}
		return next(ctx, cmds)
	}
}

func newUser(t *testing.T, env *storeEnv, userID, secret string) *Unlocked {
	t.Helper()
	u, err := env.store.CreateKey(context.Background(), userID, SecretKindPassword, []byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(u.Close)
	return u
}

func codeInput(u *Unlocked, entryID, inheritID string) CodeInput {
	return CodeInput{EntryID: entryID, UserID: u.UserID, Server: "jp", KeyVersion: u.KeyVersion, PublicKey: u.PublicKey, InheritID: inheritID, Password: "pw12345678"}
}

// ---- crypto ----

func TestNewMasterKeyRejectsBadLengthsAndVersions(t *testing.T) {
	for _, n := range []int{0, 16, 31, 33, 64} {
		if _, err := NewMasterKey(make([]byte, n), 1); !errors.Is(err, ErrMasterKey) {
			t.Fatalf("%d-byte key: err = %v", n, err)
		}
	}
	for _, v := range []int{0, -1} {
		if _, err := NewMasterKey(make([]byte, 32), v); !errors.Is(err, ErrMasterKey) {
			t.Fatalf("version %d: err = %v", v, err)
		}
	}
	if _, err := newGCM(make([]byte, 7)); err == nil {
		t.Fatal("newGCM accepted a 7-byte key")
	}
}

func TestOpenLiveRejectsTruncatedBlobs(t *testing.T) {
	master := testMaster(t, 1)
	blob := master.SealLive([]byte("code"), "job", "u1")
	for _, b := range [][]byte{nil, blob[:nonceSize], blob[:len(blob)-1]} {
		if _, err := master.OpenLive(b, "job", "u1"); !errors.Is(err, ErrDecrypt) {
			t.Fatalf("%d-byte blob: err = %v", len(b), err)
		}
	}
}

func TestKDFParamsOutsideTheSupportedRangeAreRefused(t *testing.T) {
	master := testMaster(t, 1)
	k, err := GenerateKey(master, "u1", 1, []byte("secret-1"))
	if err != nil {
		t.Fatal(err)
	}
	good := k.KDF
	if err := good.validate(); err != nil {
		t.Fatalf("generated params invalid: %v", err)
	}
	for name, mutate := range map[string]func(*KDFParams){
		"algorithm":        func(p *KDFParams) { p.Algorithm = "scrypt" },
		"short salt":       func(p *KDFParams) { p.Salt = p.Salt[:saltSize-1] },
		"zero iterations":  func(p *KDFParams) { p.Iterations = 0 },
		"many iterations":  func(p *KDFParams) { p.Iterations = maximumIterations + 1 },
		"memory too small": func(p *KDFParams) { p.Parallelism = 4; p.MemoryKiB = 31 },
		"memory too large": func(p *KDFParams) { p.MemoryKiB = maximumMemoryKiB + 1 },
		"zero parallelism": func(p *KDFParams) { p.Parallelism = 0 },
		"many lanes":       func(p *KDFParams) { p.Parallelism = maximumParallelism + 1; p.MemoryKiB = 1024 },
	} {
		p := good
		p.Salt = append([]byte(nil), good.Salt...)
		mutate(&p)
		if err := p.validate(); err == nil {
			t.Fatalf("%s: validate accepted %+v", name, p)
		}
		// A stored row with such parameters is refused before any derivation.
		bad := *k
		bad.KDF = p
		if _, err := UnwrapPrivateKey(master, &bad, []byte("secret-1")); err == nil || errors.Is(err, ErrDecrypt) {
			t.Fatalf("%s: unwrap err = %v, want a parameter error", name, err)
		}
	}
}

func TestSecretLengthIsBounded(t *testing.T) {
	master := testMaster(t, 1)
	for name, secret := range map[string][]byte{
		"empty":    nil,
		"too long": bytes.Repeat([]byte{'a'}, maxSecretBytes+1),
	} {
		if _, err := GenerateKey(master, "u1", 1, secret); !errors.Is(err, ErrDecrypt) {
			t.Fatalf("%s secret: GenerateKey err = %v", name, err)
		}
	}
	longest := bytes.Repeat([]byte{'a'}, maxSecretBytes)
	k, err := GenerateKey(master, "u1", 1, longest)
	if err != nil {
		t.Fatalf("%d-byte secret refused: %v", maxSecretBytes, err)
	}
	if _, err := UnwrapPrivateKey(master, k, nil); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("empty secret unwrap: %v", err)
	}
	priv, err := UnwrapPrivateKey(master, k, longest)
	if err != nil || len(priv) != keySize {
		t.Fatalf("unwrap = %d bytes, %v", len(priv), err)
	}
}

func TestWrappingNeedsAMasterKeyAndAKnownScheme(t *testing.T) {
	master := testMaster(t, 1)
	if _, err := GenerateKey(nil, "u1", 1, []byte("secret-1")); !errors.Is(err, ErrMasterKey) {
		t.Fatalf("GenerateKey without master: %v", err)
	}
	k, err := GenerateKey(master, "u1", 1, []byte("secret-1"))
	if err != nil {
		t.Fatal(err)
	}
	priv, err := UnwrapPrivateKey(master, k, []byte("secret-1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Rewrap(nil, k, priv, []byte("secret-2")); !errors.Is(err, ErrMasterKey) {
		t.Fatalf("Rewrap without master: %v", err)
	}
	if _, err := UnwrapPrivateKey(nil, k, []byte("secret-1")); !errors.Is(err, ErrMasterKey) {
		t.Fatalf("unwrap without master: %v", err)
	}
	if _, err := UnwrapPrivateKey(master, nil, []byte("secret-1")); !errors.Is(err, ErrMasterKey) {
		t.Fatalf("unwrap nil key: %v", err)
	}
	other := *k
	other.WrapScheme = "x25519-argon2id-v0"
	if _, err := UnwrapPrivateKey(master, &other, []byte("secret-1")); err == nil || !strings.Contains(err.Error(), "unsupported key wrap scheme") {
		t.Fatalf("unknown scheme: %v", err)
	}
	truncated := *k
	truncated.WrappedPrivate = k.WrappedPrivate[:nonceSize]
	if _, err := UnwrapPrivateKey(master, &truncated, []byte("secret-1")); !errors.Is(err, ErrMasterKey) {
		t.Fatalf("truncated wrapped key: %v", err)
	}
}

// A wrapped value that opens but is not a 32-byte X25519 key is not handed
// out as one.
func TestUnwrapRejectsAWrongSizedPrivateKey(t *testing.T) {
	master := testMaster(t, 1)
	params := DefaultKDFParams
	params.Salt = bytes.Repeat([]byte{9}, saltSize)
	k, err := wrapPrivateKey(master, "u1", 1, bytes.Repeat([]byte{5}, 16), bytes.Repeat([]byte{6}, keySize), []byte("secret-1"), params)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := UnwrapPrivateKey(master, k, []byte("secret-1")); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("err = %v", err)
	}
}

func TestSealRejectsUnusablePublicKeys(t *testing.T) {
	ad := EntryAD(purposeCredential, "e1", "u1", "jp", 1)
	if _, err := Seal(make([]byte, 31), []byte("x"), ad); err == nil {
		t.Fatal("31-byte public key accepted")
	}
	// The all-zero point yields an all-zero shared secret, which X25519 refuses.
	if _, err := Seal(make([]byte, keySize), []byte("x"), ad); err == nil {
		t.Fatal("low-order public key accepted")
	}
}

func TestOpenRejectsMalformedInput(t *testing.T) {
	master := testMaster(t, 1)
	k, _ := GenerateKey(master, "u1", 1, []byte("secret-1"))
	priv, err := UnwrapPrivateKey(master, k, []byte("secret-1"))
	if err != nil {
		t.Fatal(err)
	}
	ad := EntryAD(purposeCredential, "e1", "u1", "jp", 1)
	blob, err := Seal(k.PublicKey, []byte("cred"), ad)
	if err != nil {
		t.Fatal(err)
	}
	wrongVersion := append([]byte(nil), blob...)
	wrongVersion[0] = sealVersion + 1
	lowOrderEph := append([]byte(nil), blob...)
	clear(lowOrderEph[1 : 1+keySize])
	for name, c := range map[string]struct{ priv, blob []byte }{
		"short blob":          {priv, blob[:keySize]},
		"wrong version":       {priv, wrongVersion},
		"short private key":   {priv[:16], blob},
		"low-order ephemeral": {priv, lowOrderEph},
		"no ciphertext":       {priv, blob[:1+keySize]},
	} {
		if _, err := Open(c.priv, c.blob, ad); !errors.Is(err, ErrDecrypt) {
			t.Fatalf("%s: err = %v", name, err)
		}
	}
	if got, err := Open(priv, blob, ad); err != nil || string(got) != "cred" {
		t.Fatalf("intact blob = %q, %v", got, err)
	}
}

// ---- store: availability ----

func TestUnavailableStoreRefusesEveryCall(t *testing.T) {
	ctx := context.Background()
	env := newStoreEnv(t)
	for name, s := range map[string]*Store{
		"nil store": nil,
		"no master": NewStore(env.store.db, env.store.redis, nil),
		"no db":     NewStore(nil, env.store.redis, testMaster(t, 1)),
	} {
		if s.Available() {
			t.Fatalf("%s: Available", name)
		}
		if s == nil {
			if s.Master() != nil {
				t.Fatalf("%s: Master not nil", name)
			}
			continue
		}
		if _, err := s.KeyInfo(ctx, "u1"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s KeyInfo: %v", name, err)
		}
		if _, err := s.CreateKey(ctx, "u1", SecretKindPIN, []byte("1234")); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s CreateKey: %v", name, err)
		}
		if _, err := s.Unlock(ctx, "u1", []byte("1234")); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s Unlock: %v", name, err)
		}
		if _, err := s.Rewrap(ctx, "u1", []byte("1234"), []byte("5678")); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s Rewrap: %v", name, err)
		}
		if _, _, err := s.ResetKey(ctx, "u1"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s ResetKey: %v", name, err)
		}
		if _, err := s.PutCredential(ctx, CredentialInput{EntryID: "e1", UserID: "u1"}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s PutCredential: %v", name, err)
		}
		if _, err := s.PutCode(ctx, CodeInput{EntryID: "e1", UserID: "u1"}); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s PutCode: %v", name, err)
		}
		if _, err := s.List(ctx, "u1"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s List: %v", name, err)
		}
		if _, err := s.Get(ctx, "u1", "e1"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s Get: %v", name, err)
		}
		if err := s.Destroy(ctx, "u1", "e1"); !errors.Is(err, ErrUnavailable) {
			t.Fatalf("%s Destroy: %v", name, err)
		}
		if n, err := s.Reconcile(ctx, ""); n != 0 || err != nil {
			t.Fatalf("%s Reconcile = %d, %v", name, n, err)
		}
		if res, err := s.Reap(ctx); res != (ReapResult{}) || err != nil {
			t.Fatalf("%s Reap = %+v, %v", name, res, err)
		}
	}
	if m := env.store.Master(); m == nil || m.Version() != 1 {
		t.Fatalf("Master = %v", m)
	}
}

// ---- store: keys ----

func TestKeyInfoDescribesTheStoredKey(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	if _, err := env.store.KeyInfo(ctx, "u1"); !errors.Is(err, ErrNoKey) {
		t.Fatalf("before CreateKey: %v", err)
	}
	u, err := env.store.CreateKey(ctx, "u1", SecretKindPIN, []byte("pin-1234"))
	if err != nil {
		t.Fatal(err)
	}
	defer u.Close()
	info, err := env.store.KeyInfo(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	if info.KeyVersion != u.KeyVersion || info.SecretKind != SecretKindPIN ||
		!info.CreatedAt.Equal(env.now) || !info.UpdatedAt.Equal(env.now) {
		t.Fatalf("KeyInfo = %+v", info)
	}
	if u.SecretKind != SecretKindPIN || u.UserID != "u1" {
		t.Fatalf("Unlocked = %+v", u)
	}
	u.Close()
	if u.priv != nil {
		t.Fatal("Close kept the private key")
	}
	var nilUnlocked *Unlocked
	nilUnlocked.Close() // must not panic
}

func TestCreateKeyRefusesBadInputAndDuplicates(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	if _, err := env.store.CreateKey(ctx, "u1", "passphrase", []byte("pw-123456")); err == nil || !strings.Contains(err.Error(), "unknown secret kind") {
		t.Fatalf("unknown kind: %v", err)
	}
	if _, err := env.store.CreateKey(ctx, "u1", SecretKindPassword, nil); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("empty secret: %v", err)
	}
	if _, err := env.store.KeyInfo(ctx, "u1"); !errors.Is(err, ErrNoKey) {
		t.Fatalf("a refused CreateKey stored a key: %v", err)
	}
	first := newUser(t, env, "u1", "pw-123456")
	if _, err := env.store.CreateKey(ctx, "u1", SecretKindPassword, []byte("pw-other1")); err == nil {
		t.Fatal("second CreateKey succeeded")
	}
	// The original key is untouched.
	again, err := env.store.Unlock(ctx, "u1", []byte("pw-123456"))
	if err != nil || !bytes.Equal(again.PublicKey, first.PublicKey) {
		t.Fatalf("original key after duplicate = %v", err)
	}
	again.Close()
}

func TestUnlockAndRewrapWithoutAKey(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	if _, err := env.store.Unlock(ctx, "u1", []byte("pw-123456")); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Unlock: %v", err)
	}
	if _, err := env.store.Rewrap(ctx, "u1", []byte("pw-123456"), []byte("pw-654321")); !errors.Is(err, ErrNoKey) {
		t.Fatalf("Rewrap: %v", err)
	}
}

func TestCorruptKDFParametersAreReported(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	newUser(t, env, "u1", "pw-123456")
	env.store.db.InheritVaultKey.Update().Where(inheritvaultkey.UserIDEQ("u1")).SetKdfParams("{not json").ExecX(ctx)
	if _, err := env.store.Unlock(ctx, "u1", []byte("pw-123456")); err == nil || !strings.Contains(err.Error(), "bad KDF parameters") {
		t.Fatalf("Unlock: %v", err)
	}
	if _, err := env.store.Rewrap(ctx, "u1", []byte("pw-123456"), []byte("pw-654321")); err == nil || !strings.Contains(err.Error(), "bad KDF parameters") {
		t.Fatalf("Rewrap: %v", err)
	}
}

func TestRewrapFailuresLeaveTheOldSecretWorking(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	newUser(t, env, "u1", "pw-123456")
	if _, err := env.store.Rewrap(ctx, "u1", []byte("pw-123456"), nil); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("empty new secret: %v", err)
	}
	fail := failKeyOps(env.store.db, ent.OpUpdate)
	fail.Store(true)
	if _, err := env.store.Rewrap(ctx, "u1", []byte("pw-123456"), []byte("pw-654321")); !errors.Is(err, errInjected) {
		t.Fatalf("database error: %v", err)
	}
	fail.Store(false)
	u, err := env.store.Unlock(ctx, "u1", []byte("pw-123456"))
	if err != nil {
		t.Fatalf("old secret after failed rewraps: %v", err)
	}
	u.Close()
}

// If the key row changes version between the read and the write, the rewrap
// must not overwrite it.
func TestRewrapLosesARaceWithAKeyReplacement(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	newUser(t, env, "u1", "pw-123456")
	var armed atomic.Bool
	armed.Store(true)
	db := env.store.db
	db.InheritVaultKey.Use(func(next postgresql.Mutator) postgresql.Mutator {
		return postgresql.MutateFunc(func(ctx context.Context, m postgresql.Mutation) (postgresql.Value, error) {
			if m.Op().Is(ent.OpUpdate) && armed.CompareAndSwap(true, false) {
				db.InheritVaultKey.Update().Where(inheritvaultkey.UserIDEQ("u1")).SetKeyVersion(2).ExecX(ctx)
			}
			return next.Mutate(ctx, m)
		})
	})
	if _, err := env.store.Rewrap(ctx, "u1", []byte("pw-123456"), []byte("pw-654321")); !errors.Is(err, ErrNoKey) {
		t.Fatalf("err = %v, want ErrNoKey", err)
	}
	row := db.InheritVaultKey.Query().Where(inheritvaultkey.UserIDEQ("u1")).OnlyX(ctx)
	if row.KeyVersion != 2 {
		t.Fatalf("key version = %d", row.KeyVersion)
	}
}

func TestResetKeyReportsDatabaseErrors(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	putCredential(t, env.store, u, "e1", "cred")

	failEntries := failEntryOps(env.store.db, ent.OpDelete)
	failEntries.Store(true)
	if n, _, err := env.store.ResetKey(ctx, "u1"); n != 0 || !errors.Is(err, errInjected) {
		t.Fatalf("entry delete failure: %d, %v", n, err)
	}
	failEntries.Store(false)
	if _, err := env.store.KeyInfo(ctx, "u1"); err != nil {
		t.Fatalf("key removed although entries were not: %v", err)
	}

	failKeys := failKeyOps(env.store.db, ent.OpDelete)
	failKeys.Store(true)
	if n, _, err := env.store.ResetKey(ctx, "u1"); n != 0 || !errors.Is(err, errInjected) {
		t.Fatalf("key delete failure: %d, %v", n, err)
	}
	if _, err := env.store.Get(ctx, "u1", "e1"); err != nil {
		t.Fatalf("entry was not restored by rollback: %v", err)
	}
}

func TestNewEntryIDIsAFreshUUID(t *testing.T) {
	a, b := NewEntryID(), NewEntryID()
	if a == b {
		t.Fatal("NewEntryID repeated")
	}
	for _, id := range []string{a, b} {
		if _, err := uuid.Parse(id); err != nil {
			t.Fatalf("%q: %v", id, err)
		}
	}
}

// ---- store: writes ----

func TestPutRefusesAnUnusablePublicKey(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	bad := []byte{1, 2, 3}
	if _, err := env.store.PutCredential(ctx, CredentialInput{EntryID: "e1", UserID: "u1", Server: "jp", KeyVersion: 1, PublicKey: bad, Credential: []byte("c")}); err == nil {
		t.Fatal("PutCredential sealed to a bad key")
	}
	if _, err := env.store.PutCode(ctx, CodeInput{EntryID: "e1", UserID: "u1", Server: "jp", KeyVersion: 1, PublicKey: bad, InheritID: "i", Password: "p"}); err == nil {
		t.Fatal("PutCode sealed to a bad key")
	}
	if env.store.db.InheritVaultEntry.Query().CountX(ctx) != 0 || len(env.redis.Keys()) != 0 {
		t.Fatal("a refused write left data behind")
	}
}

func TestWritesFailWhenBothDatabaseAndRedisAreUnavailable(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	putCredential(t, env.store, u, "e1", "cred")
	noRedis := NewStore(env.brokenDB(t), nil, env.store.master)
	noRedis.now = env.store.now
	_, err := noRedis.PutCredential(ctx, CredentialInput{EntryID: "e2", UserID: "u1", Server: "jp", KeyVersion: u.KeyVersion, PublicKey: u.PublicKey, Credential: []byte("c")})
	if err == nil || !strings.Contains(err.Error(), "no redis for fallback") {
		t.Fatalf("PutCredential: %v", err)
	}
	_, err = noRedis.PutCode(ctx, codeInput(u, "e1", "CODE"))
	if err == nil || !strings.Contains(err.Error(), "no redis for fallback") {
		t.Fatalf("PutCode: %v", err)
	}
	if n, err := noRedis.Reconcile(ctx, ""); n != 0 || err != nil {
		t.Fatalf("Reconcile without redis = %d, %v", n, err)
	}
	if rec, err := noRedis.getFallback(ctx, "e1"); rec != nil || err != nil {
		t.Fatalf("getFallback without redis = %+v, %v", rec, err)
	}
}

// PostgreSQL holding the entry but refusing the code update parks a
// code-only record; once PostgreSQL is back it is applied to the row.
func TestCodeParkedWhileDatabaseDownIsAppliedLater(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	putCredential(t, env.store, u, "e1", "cred")
	env.withDBDown(t, func() {
		loc, err := env.store.PutCode(ctx, codeInput(u, "e1", "PARKEDCODE"))
		if err != nil || loc != LocationFallback {
			t.Fatalf("PutCode = %s, %v", loc, err)
		}
	})
	rec, err := env.store.getFallback(ctx, "e1")
	if err != nil || rec == nil || len(rec.CredentialSealed) != 0 || len(rec.CodeSealed) == 0 {
		t.Fatalf("parked record = %+v, %v", rec, err)
	}
	if ttl := env.redis.TTL(fallbackKeyPrefix + "e1"); ttl != CredentialRetention {
		t.Fatalf("code-only record TTL = %s, want %s", ttl, CredentialRetention)
	}
	if n, err := env.store.Reconcile(ctx, ""); n != 1 || err != nil {
		t.Fatalf("Reconcile = %d, %v", n, err)
	}
	e, err := env.store.Get(ctx, "u1", "e1")
	if err != nil {
		t.Fatal(err)
	}
	if id, _, err := u.OpenCode(e); err != nil || id != "PARKEDCODE" {
		t.Fatalf("code = %q, %v", id, err)
	}
	if cred, err := u.OpenCredential(e); err != nil || string(cred) != "cred" {
		t.Fatalf("credential = %q, %v", cred, err)
	}
}

// failGets refuses the next left GET commands.
type failGets struct{ left atomic.Int32 }

func (h *failGets) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *failGets) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}
func (h *failGets) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() == "get" && h.left.Add(-1) >= 0 {
			cmd.SetErr(errInjected)
			return errInjected
		}
		return next(ctx, cmd)
	}
}

// A code joins the credential parked for the same entry. When that record cannot
// be read, it stays as it is instead of making room for one without a credential.
func TestCodeNeverReplacesAParkedCredentialItCannotRead(t *testing.T) {
	env := newStoreEnv(t)
	u := newUser(t, env, "u1", "pw-123456")
	hook := &failGets{}
	env.store.redis.AddHook(hook)
	parked := func() *fallbackRecord {
		t.Helper()
		rec, err := env.store.getFallback(t.Context(), "e1")
		if err != nil || rec == nil || len(rec.CredentialSealed) == 0 {
			t.Fatalf("the parked credential is lost: %+v, %v", rec, err)
		}
		return rec
	}
	env.withDBDown(t, func() {
		putCredential(t, env.store, u, "e1", "cred")
		hook.left.Store(1000)
		if loc, err := env.store.PutCode(t.Context(), codeInput(u, "e1", "CODE")); !errors.Is(err, errInjected) || loc != "" {
			t.Fatalf("PutCode without the parked record = %q, %v", loc, err)
		}
		hook.left.Store(0)
		if len(parked().CodeSealed) != 0 {
			t.Fatal("the refused code was stored")
		}
		// A read that fails for a moment is tried again.
		hook.left.Store(dbWriteAttemptLimit - 1)
		if loc, err := env.store.PutCode(t.Context(), codeInput(u, "e1", "CODE")); err != nil || loc != LocationFallback {
			t.Fatalf("PutCode after a short failure = %q, %v", loc, err)
		}
		if len(parked().CodeSealed) == 0 {
			t.Fatal("the code was not stored")
		}
		// A record that is not understood is no reason to write another one.
		if err := env.redis.Set(fallbackKeyPrefix+"e1", "{not json"); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.PutCode(t.Context(), codeInput(u, "e1", "CODE")); err == nil {
			t.Fatal("PutCode replaced a record that it could not read")
		}
		if got, _ := env.redis.Get(fallbackKeyPrefix + "e1"); got != "{not json" {
			t.Fatalf("the record is now %s", got)
		}
	})
}

// A parked code older than the one PostgreSQL already holds is dropped.
func TestOlderParkedCodeDoesNotOverwriteANewerOne(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	putCredential(t, env.store, u, "e1", "cred")
	env.withDBDown(t, func() {
		if _, err := env.store.PutCode(ctx, codeInput(u, "e1", "OLDCODE")); err != nil {
			t.Fatal(err)
		}
	})
	env.now = env.now.Add(time.Hour)
	if loc, err := env.store.PutCode(ctx, codeInput(u, "e1", "NEWCODE")); err != nil || loc != LocationDB {
		t.Fatalf("PutCode = %s, %v", loc, err)
	}
	if n, err := env.store.Reconcile(ctx, "u1"); n != 1 || err != nil {
		t.Fatalf("Reconcile = %d, %v", n, err)
	}
	if env.redis.Exists(fallbackKeyPrefix + "e1") {
		t.Fatal("stale parked code kept")
	}
	e, _ := env.store.Get(ctx, "u1", "e1")
	if id, _, err := u.OpenCode(e); err != nil || id != "NEWCODE" {
		t.Fatalf("code = %q, %v", id, err)
	}
}

func TestPutCodeOnAnEntryParkedForSomeoneElse(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	u2 := newUser(t, env, "u2", "pw-other1")
	env.withDBDown(t, func() { putCredential(t, env.store, u, "e1", "cred") })
	if _, err := env.store.PutCode(ctx, codeInput(u2, "e1", "HIJACK")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other owner: %v", err)
	}
	if _, err := env.store.PutCode(ctx, codeInput(u, "missing", "X")); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown entry: %v", err)
	}
	// The owner's own code update goes onto the parked record.
	if loc, err := env.store.PutCode(ctx, codeInput(u, "e1", "OWNCODE")); err != nil || loc != LocationFallback {
		t.Fatalf("owner PutCode = %s, %v", loc, err)
	}
	rec, _ := env.store.getFallback(ctx, "e1")
	if rec == nil || rec.UserID != "u1" || len(rec.CredentialSealed) == 0 || len(rec.CodeSealed) == 0 {
		t.Fatalf("parked record = %+v", rec)
	}
}

// A job whose context has already ended still gets its credential parked:
// the waits stop, but nothing is lost.
func TestCancelledContextStillParksTheCredential(t *testing.T) {
	env := newStoreEnv(t)
	u := newUser(t, env, "u1", "pw-123456")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	env.withDBDown(t, func() {
		loc, err := env.store.PutCredential(ctx, CredentialInput{EntryID: "e1", UserID: "u1", Server: "jp", KeyVersion: u.KeyVersion, PublicKey: u.PublicKey, Credential: []byte("c")})
		if err != nil || loc != LocationFallback {
			t.Fatalf("PutCredential = %s, %v", loc, err)
		}
	})
	if !env.redis.Exists(fallbackKeyPrefix + "e1") {
		t.Fatal("credential not parked")
	}
}

func TestRetryDBStopsWaitingWhenTheContextEnds(t *testing.T) {
	saved := dbWriteBackoff
	dbWriteBackoff = func(int) time.Duration { return time.Hour }
	t.Cleanup(func() { dbWriteBackoff = saved })
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	calls := 0
	err := (&Store{}).retryDB(ctx, func(context.Context) error { calls++; return errInjected })
	if calls != 1 || !errors.Is(err, errInjected) || !errors.Is(err, context.Canceled) {
		t.Fatalf("calls = %d, err = %v", calls, err)
	}
	calls = 0
	err = (&Store{}).retryDB(context.Background(), func(context.Context) error {
		calls++
		if calls == 1 {
			return nil
		}
		return errInjected
	})
	if err != nil || calls != 1 {
		t.Fatalf("success on first try: calls = %d, err = %v", calls, err)
	}
}

func TestPutFallbackGivesUpAfterRepeatedRedisErrors(t *testing.T) {
	env := newStoreEnv(t)
	hook := &failTxPipelines{}
	env.store.redis.AddHook(hook)
	hook.on.Store(true)
	err := env.store.putFallback(fallbackRecord{ID: "e1", UserID: "u1", CredentialExpiresAt: env.now.Add(-time.Hour)})
	if !errors.Is(err, errInjected) {
		t.Fatalf("err = %v", err)
	}
	if env.redis.Exists(fallbackKeyPrefix + "e1") {
		t.Fatal("record written despite the error")
	}
	hook.on.Store(false)
	// An already-expired credential still gets a positive TTL.
	if err := env.store.putFallback(fallbackRecord{ID: "e1", UserID: "u1", CredentialExpiresAt: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if ttl := env.redis.TTL(fallbackKeyPrefix + "e1"); ttl != CredentialRetention {
		t.Fatalf("TTL = %s", ttl)
	}
	if !env.redis.Exists(fallbackIndexKey) || !env.redis.Exists(fallbackUserPrefix+"u1") {
		t.Fatal("indexes not written")
	}
}

// ---- store: fallback reads and reconcile ----

func TestGetFallbackHandlesMissingGarbledAndFailingRecords(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	if rec, err := env.store.getFallback(ctx, "missing"); rec != nil || err != nil {
		t.Fatalf("missing = %+v, %v", rec, err)
	}
	if err := env.redis.Set(fallbackKeyPrefix+"garbled", "{not json"); err != nil {
		t.Fatal(err)
	}
	if rec, err := env.store.getFallback(ctx, "garbled"); rec != nil || err == nil {
		t.Fatalf("garbled = %+v, %v", rec, err)
	}
	env.redis.SetError("LOADING")
	defer env.redis.SetError("")
	if rec, err := env.store.getFallback(ctx, "missing"); rec != nil || err == nil {
		t.Fatalf("redis error = %+v, %v", rec, err)
	}
}

func TestReconcileErrorsKeepTheParkedRecords(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	env.withDBDown(t, func() {
		putCredential(t, env.store, u, "e1", "cred")
		if _, err := env.store.Reconcile(ctx, "u1"); err == nil {
			t.Fatal("Reconcile with PostgreSQL down reported no error")
		}
	})
	if !env.redis.Exists(fallbackKeyPrefix + "e1") {
		t.Fatal("record dropped although it was not moved")
	}

	env.redis.SetError("LOADING")
	if n, err := env.store.Reconcile(ctx, "u1"); n != 0 || err == nil {
		t.Fatalf("redis error = %d, %v", n, err)
	}
	env.redis.SetError("")

	if err := env.redis.Set(fallbackKeyPrefix+"e1", "{not json"); err != nil {
		t.Fatal(err)
	}
	if n, err := env.store.Reconcile(ctx, "u1"); n != 0 || err == nil {
		t.Fatalf("garbled record = %d, %v", n, err)
	}
	if env.store.db.InheritVaultEntry.Query().CountX(ctx) != 0 {
		t.Fatal("garbled record reached PostgreSQL")
	}
}

// When the move succeeds but the Redis cleanup fails, the row is in
// PostgreSQL and the next pass removes the leftover record.
func TestReconcileReportsAFailedCleanupAndRecovers(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	env.withDBDown(t, func() { putCredential(t, env.store, u, "e1", "cred") })
	hook := &failTxPipelines{}
	env.store.redis.AddHook(hook)
	hook.on.Store(true)
	if n, err := env.store.Reconcile(ctx, ""); n != 0 || !errors.Is(err, errInjected) {
		t.Fatalf("Reconcile = %d, %v", n, err)
	}
	hook.on.Store(false)
	if env.store.db.InheritVaultEntry.Query().CountX(ctx) != 1 {
		t.Fatal("row not inserted")
	}
	if n, err := env.store.Reconcile(ctx, ""); n != 1 || err != nil {
		t.Fatalf("second Reconcile = %d, %v", n, err)
	}
	if env.redis.Exists(fallbackKeyPrefix + "e1") {
		t.Fatal("leftover record kept")
	}
	e, err := env.store.Get(ctx, "u1", "e1")
	if err != nil || e.Pending {
		t.Fatalf("Get = %+v, %v", e, err)
	}
}

func TestReconcileDropsDanglingAndInapplicableRecords(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	putCredential(t, env.store, u, "e1", "cred")

	// An index entry whose record has expired.
	env.redis.SAdd(fallbackIndexKey, "ghost")
	env.redis.SAdd(fallbackUserPrefix+"u1", "ghost")
	// A code update for a row that no longer exists.
	now := env.now
	if err := env.store.putFallback(fallbackRecord{ID: "gone", UserID: "u1", Server: "jp", KeyVersion: 1, CodeSealed: []byte{1}, CodeIssuedAt: &now}); err != nil {
		t.Fatal(err)
	}
	// A record naming another owner for u1's row.
	if err := env.store.putFallback(fallbackRecord{ID: "e1", UserID: "u2", Server: "jp", KeyVersion: 1, CodeSealed: []byte{1}, CodeIssuedAt: &now}); err != nil {
		t.Fatal(err)
	}

	if n, err := env.store.Reconcile(ctx, "u1"); n != 1 || err != nil {
		t.Fatalf("Reconcile(u1) = %d, %v", n, err)
	}
	for _, set := range []string{fallbackIndexKey, fallbackUserPrefix + "u1"} {
		if ok, _ := env.redis.SIsMember(set, "ghost"); ok {
			t.Fatalf("ghost still in %s", set)
		}
	}
	if env.store.db.InheritVaultEntry.Query().CountX(ctx) != 1 {
		t.Fatal("a code-only record created a row")
	}
	if n, err := env.store.Reconcile(ctx, "u2"); n != 1 || err != nil {
		t.Fatalf("Reconcile(u2) = %d, %v", n, err)
	}
	row := env.store.db.InheritVaultEntry.GetX(ctx, "e1")
	if row.UserID != "u1" || (row.CodeSealed != nil && len(*row.CodeSealed) > 0) || row.CodeIssuedAt != nil {
		t.Fatalf("another owner's record changed the row: %+v", row)
	}
	if keys := env.redis.Keys(); len(keys) != 0 {
		t.Fatalf("redis keys left: %v", keys)
	}
}

// While a parked record cannot be moved, List and Get still show it as
// pending, and an entry already in PostgreSQL is not listed twice.
func TestListAndGetShowRecordsStillParked(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	putCredential(t, env.store, u, "indb", "cred-db")
	env.withDBDown(t, func() {
		putCredential(t, env.store, u, "parked", "cred-parked")
		if _, err := env.store.PutCode(ctx, codeInput(u, "indb", "CODE")); err != nil {
			t.Fatal(err)
		}
	})
	// A parked record past its retention is not shown.
	expired := env.now.Add(-time.Minute)
	if err := env.store.putFallback(fallbackRecord{ID: "expired", UserID: "u1", Server: "jp", KeyVersion: 1, CredentialSealed: []byte{1}, CredentialExpiresAt: expired}); err != nil {
		t.Fatal(err)
	}
	failCreate := failEntryOps(env.store.db, ent.OpCreate)
	failUpdate := failEntryOps(env.store.db, ent.OpUpdateOne)
	failCreate.Store(true)
	failUpdate.Store(true)

	entries, err := env.store.List(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, e := range entries {
		got[e.ID] = e.Pending
	}
	if len(entries) != 2 || got["indb"] || !got["parked"] {
		t.Fatalf("List = %v", got)
	}
	e, err := env.store.Get(ctx, "u1", "parked")
	if err != nil || !e.Pending {
		t.Fatalf("Get parked = %+v, %v", e, err)
	}
	if cred, err := u.OpenCredential(e); err != nil || string(cred) != "cred-parked" {
		t.Fatalf("parked credential = %q, %v", cred, err)
	}
	if _, err := env.store.Get(ctx, "u2", "parked"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other owner Get parked: %v", err)
	}
	if _, err := env.store.Get(ctx, "u1", "expired"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get expired parked: %v", err)
	}
	if others, err := env.store.List(ctx, "u2"); err != nil || len(others) != 0 {
		t.Fatalf("List(u2) = %v, %v", others, err)
	}
}

func TestGetAndListReportDatabaseErrorsAndExpiry(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	putCredential(t, env.store, u, "e1", "cred")
	env.withDBDown(t, func() {
		if _, err := env.store.List(ctx, "u1"); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("List: %v", err)
		}
		if _, err := env.store.Get(ctx, "u1", "e1"); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("Get: %v", err)
		}
		if err := env.store.Destroy(ctx, "u1", "e1"); err == nil || errors.Is(err, ErrNotFound) {
			t.Fatalf("Destroy: %v", err)
		}
	})
	env.now = env.now.Add(CredentialRetention)
	if _, err := env.store.Get(ctx, "u1", "e1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired Get: %v", err)
	}
	if entries, err := env.store.List(ctx, "u1"); err != nil || len(entries) != 0 {
		t.Fatalf("expired List = %v, %v", entries, err)
	}
}

// ---- store: open, destroy, reap ----

func TestOpenCodeErrors(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	putCredential(t, env.store, u, "e1", "cred")
	e, err := env.store.Get(ctx, "u1", "e1")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := u.OpenCode(e); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no code: %v", err)
	}
	if _, err := env.store.PutCode(ctx, codeInput(u, "e1", "CODE")); err != nil {
		t.Fatal(err)
	}
	e, _ = env.store.Get(ctx, "u1", "e1")
	stale := &Unlocked{UserID: "u1", KeyVersion: u.KeyVersion + 1, priv: u.priv}
	if _, _, err := stale.OpenCode(e); !errors.Is(err, ErrStale) {
		t.Fatalf("stale key: %v", err)
	}
	tampered := *e
	tampered.CodeSealed = append([]byte(nil), e.CodeSealed...)
	tampered.CodeSealed[len(tampered.CodeSealed)-1] ^= 1
	if _, _, err := u.OpenCode(&tampered); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("tampered code: %v", err)
	}
	// A seal that opens but does not hold a code payload.
	notJSON, err := Seal(u.PublicKey, []byte("not a code"), EntryAD(purposeCode, e.ID, e.UserID, e.Server, e.KeyVersion))
	if err != nil {
		t.Fatal(err)
	}
	odd := *e
	odd.CodeSealed = notJSON
	if _, _, err := u.OpenCode(&odd); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("non-JSON payload: %v", err)
	}
	// The credential blob is not accepted as a code (purpose is bound).
	swapped := *e
	swapped.CodeSealed = e.CredentialSealed
	if _, _, err := u.OpenCode(&swapped); !errors.Is(err, ErrDecrypt) {
		t.Fatalf("credential as code: %v", err)
	}
	if id, pw, err := u.OpenCode(e); err != nil || id != "CODE" || pw != "pw12345678" {
		t.Fatalf("intact code = %q %q %v", id, pw, err)
	}
	if bytes.Contains(e.CodeSealed, []byte("pw12345678")) {
		t.Fatal("code sealed in the clear")
	}
}

func TestDestroyParkedEntry(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	env.withDBDown(t, func() { putCredential(t, env.store, u, "parked", "cred") })
	parked, err := env.redis.Get(fallbackKeyPrefix + "parked")
	if err != nil {
		t.Fatal(err)
	}
	failCreate := failEntryOps(env.store.db, ent.OpCreate)
	failCreate.Store(true) // keep it parked through Get's reconcile

	if err := env.store.Destroy(ctx, "u2", "parked"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other owner: %v", err)
	}
	if !env.redis.Exists(fallbackKeyPrefix + "parked") {
		t.Fatal("other owner's Destroy removed the record")
	}
	if err := env.store.Destroy(ctx, "u1", "parked"); err != nil {
		t.Fatal(err)
	}
	if keys := env.redis.Keys(); len(keys) != 1 || keys[0] != fallbackTombstonePrefix+"u1:parked" {
		t.Fatalf("redis keys left: %v", keys)
	}
	failCreate.Store(false)
	// A stale Redis restore can contain a parked record after the database
	// transaction already acknowledged destruction.
	env.redis.Del(fallbackTombstonePrefix + "u1:parked")
	if err := env.redis.Set(fallbackKeyPrefix+"parked", parked); err != nil {
		t.Fatal(err)
	}
	if _, err := env.redis.SAdd(fallbackUserPrefix+"u1", "parked"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Reconcile(ctx, "u1"); err != nil {
		t.Fatal(err)
	}
	if exists, err := env.store.db.InheritVaultEntry.Query().Exist(ctx); err != nil || exists {
		t.Fatalf("destroyed entry reappeared: %v", err)
	}
	if _, err := env.store.Get(ctx, "u1", "parked"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after destroy: %v", err)
	}
	if err := env.store.Destroy(ctx, "u1", "parked"); err != nil {
		t.Fatalf("second Destroy: %v", err)
	}
}

func TestLiveOwnerReservationBlocksEntryDestruction(t *testing.T) {
	env := newStoreEnv(t)
	u := newUser(t, env, "u1", "pw-123456")
	putCredential(t, env.store, u, "entry", "sealed-fixture")
	ctx, release, err := env.store.ReserveLiveOwner(t.Context(), "u1")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	wait, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := env.store.Destroy(wait, "u1", "entry"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("destroy during use = %v", err)
	}
	if _, err := env.store.Get(ctx, "u1", "entry"); err != nil {
		t.Fatal(err)
	}
	release()
	if err := env.store.Destroy(t.Context(), "u1", "entry"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.Get(t.Context(), "u1", "entry"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Get after destruction: %v", err)
	}
}

func TestDestroyReportsAFailedRedisCleanup(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	env.withDBDown(t, func() { putCredential(t, env.store, u, "parked", "cred") })
	hook := &failTxPipelines{}
	env.store.redis.AddHook(hook)
	hook.on.Store(true)
	if err := env.store.Destroy(ctx, "u1", "parked"); !errors.Is(err, errInjected) {
		t.Fatalf("err = %v", err)
	}
	if !env.redis.Exists(fallbackKeyPrefix + "parked") {
		t.Fatal("record missing although the cleanup failed")
	}
}

func TestDestroyRetryCompletesRedisCleanupAfterDatabaseCommit(t *testing.T) {
	env := newStoreEnv(t)
	ctx := t.Context()
	owner := newUser(t, env, "u1", "fixture-password")
	putCredential(t, env.store, owner, "entry", "fixture-credential")
	env.redis.SetError("LOADING")
	if err := env.store.Destroy(ctx, owner.UserID, "entry"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("failed marker write returned %v", err)
	}
	row := env.store.db.InheritVaultEntry.GetX(ctx, "entry")
	if row.DestroyedAt == nil || len(row.CredentialSealed) != 0 {
		t.Fatal("Redis outage prevented PostgreSQL destruction")
	}
	if err := env.store.Destroy(ctx, owner.UserID, "unknown"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("unread fallback was treated as absent: %v", err)
	}
	env.redis.SetError("")
	if err := env.store.Destroy(ctx, "u2", "entry"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("other owner inherited tombstone authorization: %v", err)
	}
	if err := env.store.Destroy(ctx, owner.UserID, "entry"); err != nil || !env.redis.Exists(fallbackTombstonePrefix+"u1:entry") {
		t.Fatalf("retry did not install a Redis tombstone: %v", err)
	}
}

func TestReconcileDoesNotDeleteNewerParkedSnapshot(t *testing.T) {
	env := newStoreEnv(t)
	ctx := t.Context()
	owner := newUser(t, env, "u1", "fixture-password")
	putCredential(t, env.store, owner, "entry", "fixture-credential")
	rec := fallbackRecord{ID: "entry", UserID: owner.UserID, KeyVersion: owner.KeyVersion, CredentialExpiresAt: env.now.Add(time.Hour)}
	if err := env.store.putFallback(rec); err != nil {
		t.Fatal(err)
	}
	_, snapshot, err := env.store.getFallbackSnapshot(ctx, rec.ID)
	if err != nil {
		t.Fatal(err)
	}
	rec.CodeSealed = []byte("new fixture ciphertext")
	if err := env.store.putFallback(rec); err != nil {
		t.Fatal(err)
	}
	if err := env.store.dropFallbackSnapshot(ctx, rec.ID, owner.UserID, snapshot); err != nil {
		t.Fatal(err)
	}
	current, err := env.store.getFallback(ctx, rec.ID)
	if err != nil || current == nil || !bytes.Equal(current.CodeSealed, rec.CodeSealed) {
		t.Fatalf("newer parked code was lost: %v", err)
	}
	for _, key := range []string{fallbackIndexKey, fallbackUserPrefix + owner.UserID} {
		if active, err := env.store.redis.SIsMember(ctx, key, rec.ID).Result(); err != nil || !active {
			t.Fatalf("newer snapshot lost its index: %v", err)
		}
	}
}

func TestGetUnderReservationReconcilesTheRequestedCode(t *testing.T) {
	env := newStoreEnv(t)
	ctx := t.Context()
	owner := newUser(t, env, "u1", "fixture-password")
	putCredential(t, env.store, owner, "entry", "fixture-credential")
	fail := failEntryOps(env.store.db, ent.OpUpdate)
	fail.Store(true)
	loc, err := env.store.PutCode(ctx, CodeInput{
		EntryID: "entry", UserID: owner.UserID, Server: "jp", KeyVersion: owner.KeyVersion, PublicKey: owner.PublicKey,
		InheritID: "issued-id", Password: "new-pass",
	})
	if err != nil || loc != LocationFallback {
		t.Fatalf("unable to park code: %v, %v", loc, err)
	}
	fail.Store(false)
	reserved, release, err := env.store.ReserveLiveOwner(ctx, owner.UserID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	entry, err := env.store.Get(reserved, owner.UserID, "entry")
	if err != nil {
		t.Fatal(err)
	}
	id, password, err := owner.OpenCode(entry)
	if err != nil || id != "issued-id" || password != "new-pass" {
		t.Fatalf("reserved read missed parked code: %v", err)
	}
}

func TestCredentialInsertRecognizesCommittedRetry(t *testing.T) {
	env := newStoreEnv(t)
	ctx := t.Context()
	owner := newUser(t, env, "u1", "fixture-password")
	rec := fallbackRecord{
		ID: "retry", UserID: owner.UserID, Server: "jp", KeyVersion: owner.KeyVersion,
		CredentialSealed: []byte("sealed fixture"), WrapScheme: EntryWrapScheme,
		CredentialExpiresAt: env.now.Add(CredentialRetention), CreatedAt: env.now, UpdatedAt: env.now,
	}
	for range 2 {
		if err := env.store.insertEntry(ctx, rec); err != nil {
			t.Fatal(err)
		}
	}
	rec.CredentialSealed = []byte("different sealed fixture")
	if err := env.store.insertEntry(ctx, rec); !postgresql.IsConstraintError(err) {
		t.Fatalf("unrelated duplicate accepted: %v", err)
	}
}

func TestReapWithNothingToDo(t *testing.T) {
	env := newStoreEnv(t)
	res, err := env.store.Reap(context.Background())
	if err != nil || res != (ReapResult{}) {
		t.Fatalf("Reap = %+v, %v", res, err)
	}
}

// What the vault promises to delete goes on time, with or without the master key.
func TestReapNeedsNoMasterKey(t *testing.T) {
	env := newStoreEnv(t)
	ctx := t.Context()
	u := newUser(t, env, "u1", "pw-123456")
	for _, id := range []string{"expired", "code", "destroyed", "parked"} {
		if id == "parked" {
			env.withDBDown(t, func() { putCredential(t, env.store, u, id, "cred") })
			continue
		}
		putCredential(t, env.store, u, id, "cred")
	}
	if _, err := env.store.PutCode(ctx, codeInput(u, "code", "NEWCODE000000001")); err != nil {
		t.Fatal(err)
	}
	if err := env.store.Destroy(ctx, "u1", "destroyed"); err != nil {
		t.Fatal(err)
	}
	env.store.db.InheritVaultEntry.UpdateOneID("expired").SetCredentialExpiresAt(env.now).ExecX(ctx)
	env.now = env.now.Add(CodeLifetime + time.Minute)

	keyless := NewStore(env.store.db, env.store.redis, nil)
	keyless.now = env.store.now
	runCtx, cancel := context.WithCancel(ctx)
	wait := StartReaper(runCtx, keyless, time.Hour, nil)
	waitFor(t, "the first pass", func() bool {
		rows := env.store.db.InheritVaultEntry.Query().AllX(ctx)
		return len(rows) == 2 && !slices.ContainsFunc(rows, func(e *postgresql.InheritVaultEntry) bool {
			return e.ID != "code" && e.ID != "parked" || e.CodeSealed != nil && len(*e.CodeSealed) > 0
		})
	})
	cancel()
	wait()
	// The credentials that are still good can be opened once the key is back.
	entry, err := env.store.Get(ctx, "u1", "parked")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := u.OpenCredential(entry); err != nil || string(got) != "cred" {
		t.Fatalf("credential = %q, %v", got, err)
	}
}

func TestReapReportsDatabaseErrors(t *testing.T) {
	env := newStoreEnv(t)
	env.store.db = env.brokenDB(t)
	if res, err := env.store.Reap(context.Background()); err == nil || res != (ReapResult{}) {
		t.Fatalf("Reap = %+v, %v", res, err)
	}
}

// ---- reaper ----

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestStartReaperIsANoOpWithoutAVault(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, s := range []*Store{nil, NewStore(nil, nil, nil)} {
		wait := StartReaper(ctx, s, time.Millisecond, nil)
		done := make(chan struct{})
		go func() { wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("wait blocked for an unavailable store")
		}
	}
}

func TestStartReaperRunsAtStartAndOnEveryTickUntilCancelled(t *testing.T) {
	env := newStoreEnv(t)
	ctx := context.Background()
	u := newUser(t, env, "u1", "pw-123456")
	putCredential(t, env.store, u, "e1", "cred")
	if err := env.store.Destroy(ctx, "u1", "e1"); err != nil {
		t.Fatal(err)
	}
	var passes atomic.Int32
	env.store.db.InheritVaultEntry.Use(func(next postgresql.Mutator) postgresql.Mutator {
		return postgresql.MutateFunc(func(ctx context.Context, m postgresql.Mutation) (postgresql.Value, error) {
			if m.Op().Is(ent.OpDelete) {
				passes.Add(1)
			}
			return next.Mutate(ctx, m)
		})
	})
	logs := &syncBuffer{}
	runCtx, cancel := context.WithCancel(ctx)
	wait := StartReaper(runCtx, env.store, time.Millisecond, harukiLogger.NewLogger("test", "INFO", logs))
	waitFor(t, "three reap passes", func() bool { return passes.Load() >= 3 })
	cancel()
	wait()
	after := passes.Load()
	if n := env.store.db.InheritVaultEntry.Query().CountX(ctx); n != 0 {
		t.Fatalf("%d rows left", n)
	}
	out := logs.String()
	if strings.Count(out, "deleted=1") != 1 || strings.Contains(out, "WARN") {
		t.Fatalf("logs = %q", out)
	}
	if passes.Load() != after {
		t.Fatal("reaper kept running after wait returned")
	}
}

func TestStartReaperLogsFailuresAndUsesTheDefaultInterval(t *testing.T) {
	env := newStoreEnv(t)
	env.store.db = env.brokenDB(t)
	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	wait := StartReaper(ctx, env.store, 0, harukiLogger.NewLogger("test", "INFO", logs))
	waitFor(t, "the reaper warning", func() bool { return strings.Contains(logs.String(), "Inherit vault reaper:") })
	cancel()
	wait()
	out := logs.String()
	if !strings.Contains(out, "WARN") || strings.Count(out, "Inherit vault reaper:") != 1 {
		t.Fatalf("logs = %q", out)
	}
}

func TestTombstonesRefuseFallbackAndNewCodeWrites(t *testing.T) {
	env := newStoreEnv(t)
	ctx := t.Context()
	owner := newUser(t, env, "u1", "fixture-password")
	putCredential(t, env.store, owner, "entry", "fixture-credential")
	if err := env.store.Destroy(ctx, owner.UserID, "entry"); err != nil {
		t.Fatal(err)
	}
	record := fallbackRecord{ID: "entry", UserID: owner.UserID, KeyVersion: owner.KeyVersion, CredentialExpiresAt: env.now.Add(time.Hour)}
	if err := env.store.putFallback(record); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Redis accepted a tombstoned fallback: %v", err)
	}
	if err := env.store.insertEntry(ctx, record); !errors.Is(err, ErrNotFound) {
		t.Fatalf("PostgreSQL accepted a tombstoned entry: %v", err)
	}
	if _, err := env.store.PutCode(ctx, CodeInput{
		EntryID: "entry", UserID: owner.UserID, Server: "jp", KeyVersion: owner.KeyVersion,
		PublicKey: owner.PublicKey, InheritID: "fixture-id", Password: "fixture-code",
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("tombstoned entry accepted a new code: %v", err)
	}
	if _, err := env.store.PutCredential(ctx, CredentialInput{
		EntryID: "entry", UserID: owner.UserID, Server: "jp", KeyVersion: owner.KeyVersion,
		PublicKey: owner.PublicKey, Credential: []byte("fixture-credential"),
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("tombstoned entry accepted a new credential: %v", err)
	}
}

func TestVaultOwnerReservationRejectsUnavailableAndInactiveAccounts(t *testing.T) {
	env := newStoreEnv(t)
	ctx := t.Context()
	var disabled Store
	if _, _, err := disabled.ReserveLiveOwner(ctx, "u1"); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("disabled reserve returned %v", err)
	}
	env.store.db.User.UpdateOneID("u2").SetBanned(true).ExecX(ctx)
	for _, id := range []string{"u2", "unknown"} {
		if _, _, err := env.store.ReserveLiveOwner(ctx, id); !errors.Is(err, ErrNotFound) {
			t.Fatalf("inactive reserve returned %v", err)
		}
	}
	reserved, release, err := env.store.ReserveLiveOwner(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if !env.store.ownerReserved(reserved, "u1") || env.store.ownerReserved(reserved, "u2") {
		t.Fatal("reservation scope was not bound to the owner")
	}
	_, nestedRelease, err := env.store.reserveOwner(reserved, "u1")
	if err != nil {
		t.Fatal(err)
	}
	nestedRelease()
	if !env.store.ownerReserved(reserved, "u1") {
		t.Fatal("nested work released the outer reservation")
	}
	release()
	if env.store.ownerReserved(reserved, "u1") {
		t.Fatal("expired reservation was still active")
	}
}

func TestFallbackReconcileIgnoresChangedOrGoneOwner(t *testing.T) {
	env := newStoreEnv(t)
	record := fallbackRecord{ID: "entry", UserID: "u2", CredentialExpiresAt: env.now.Add(time.Hour)}
	if err := env.store.putFallback(record); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"entry", "absent"} {
		if err := env.store.reconcileRecord(t.Context(), id, "u1"); err != nil {
			t.Fatal(err)
		}
	}
	if !env.redis.Exists(fallbackKeyPrefix+"entry") || env.store.db.InheritVaultEntry.Query().ExistX(t.Context()) {
		t.Fatal("a stale owner reservation changed the fallback")
	}
}

func TestDestroyRollsBackIfTombstoneCannotBeRecorded(t *testing.T) {
	env := newStoreEnv(t)
	ctx := t.Context()
	owner := newUser(t, env, "u1", "fixture-password")
	putCredential(t, env.store, owner, "entry", "fixture-credential")
	env.store.db.InheritVaultTombstone.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if m.Op().Is(ent.OpCreate) {
				return nil, errInjected
			}
			return next.Mutate(ctx, m)
		})
	})
	if err := env.store.Destroy(ctx, owner.UserID, "entry"); !errors.Is(err, errInjected) {
		t.Fatalf("destroy returned %v", err)
	}
	if entry, err := env.store.Get(ctx, owner.UserID, "entry"); err != nil || len(entry.CredentialSealed) == 0 {
		t.Fatalf("rollback lost the original credential: %v", err)
	}
}

func TestVaultReadsDoNotExposeFallbackWhenTombstonesCannotBeRead(t *testing.T) {
	env := newStoreEnv(t)
	ctx := t.Context()
	record := fallbackRecord{ID: "entry", UserID: "u1", CredentialExpiresAt: env.now.Add(time.Hour)}
	if err := env.store.putFallback(record); err != nil {
		t.Fatal(err)
	}
	env.store.db.InheritVaultTombstone.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(context.Context, ent.Query) (ent.Value, error) { return nil, errInjected })
	}))
	if items, err := env.store.List(ctx, "u1"); !errors.Is(err, errInjected) || len(items) != 0 {
		t.Fatalf("fallback was listed despite unknown tombstone state: %v", err)
	}
	if item, err := env.store.Get(ctx, "u1", "entry"); !errors.Is(err, errInjected) || item != nil {
		t.Fatalf("fallback was returned despite unknown tombstone state: %v", err)
	}
}

func TestKDFAdmissionHonorsCancelledContext(t *testing.T) {
	for range cap(kdfSlots) {
		kdfSlots <- struct{}{}
	}
	defer func() {
		for range cap(kdfSlots) {
			<-kdfSlots
		}
	}()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	params := DefaultKDFParams
	params.Salt = make([]byte, saltSize)
	if _, err := deriveSecretKey(ctx, []byte("test-secret"), params); !errors.Is(err, ErrKDFBusy) {
		t.Fatalf("derive with cancelled context: %v", err)
	}
}
