package upload

import (
	"crypto/ecdh"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/inheritvault"
)

// A stored public key that does not belong to the private key makes the vault
// unavailable. No secret of the owner is called wrong, no attempt is used up and
// nothing suggests a reset.
func TestAnotherPublicKeyMakesTheVaultUnavailable(t *testing.T) {
	env := newInheritTestEnv(t)
	_, job := env.runToSuccess()
	entryID := job["vault_entry_id"].(string)
	other, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	right := env.vaultClient.InheritVaultKey.Query().OnlyX(t.Context()).PublicKey
	env.vaultClient.InheritVaultKey.Update().SetPublicKey(other.PublicKey().Bytes()).ExecX(t.Context())
	refused := func(what string, body map[string]any) {
		t.Helper()
		for range unlockAttemptLimit + 1 {
			env.redis.Del(unlockWorkPrefix + testOwner)
			expectCode(t, what, env.reveal(entryID, body), errVaultUnavailable)
		}
	}
	refused("reveal", ownerPW())
	refused("move to a PIN", movePIN(testOwnerPassword, testVaultPIN))
	env.password[testOwner] = testChangedPW
	refused("carry over", map[string]any{"password": testChangedPW, "previous_password": testOwnerPassword})

	env.vaultClient.InheritVaultKey.Update().SetPublicKey(right).ExecX(t.Context())
	env.password[testOwner] = testOwnerPassword
	env.redis.Del(unlockWorkPrefix + testOwner)
	expectOK(t, "reveal with the right public key", env.reveal(entryID, ownerPW()))
}

// When the owner replaced the key after confirming, the job does not take the
// new public key from the database on trust: the master key has to vouch for it,
// or the job stops before the code is used.
func TestJobDoesNotSealToAnUnverifiedKey(t *testing.T) {
	env := newInheritTestEnv(t)
	id, right := env.confirmThenReplaceKey(t)
	other, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	env.vaultClient.InheritVaultKey.Update().SetPublicKey(other.PublicKey().Bytes()).ExecX(t.Context())
	env.confirmWith(id, right.confirmed)
	job := env.waitStatus(id, "failed")
	if env.game.called("execute") || job["code_state"] != "unused" || !strings.Contains(errorMessage(job), codeValidClaim) {
		t.Fatalf("job = %v, calls = %v", job, env.game.calls)
	}
	// The next job works with the new key.
	env.vaultClient.InheritVaultKey.Update().SetPublicKey(right.current).ExecX(t.Context())
	env.runToSuccess()
}

func TestJobSealsToTheKeyThatReplacedTheConfirmedOne(t *testing.T) {
	env := newInheritTestEnv(t)
	id, keys := env.confirmThenReplaceKey(t)
	env.confirmWith(id, keys.confirmed)
	job := env.waitStatus(id, "succeeded")
	expectOK(t, "reveal with the new key", env.reveal(job["vault_entry_id"].(string), ownerPW()))
}

type replacedKey struct {
	confirmed confirmation
	current   []byte
}

func (env *inheritTestEnv) confirmWith(id string, with confirmation) {
	rt := env.svc.registry.get(id)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.confirmed = true
	rt.confirmCh <- with
}

// confirmThenReplaceKey brings a job to its confirmation and gives the owner
// another key than the one the confirmation names.
func (env *inheritTestEnv) confirmThenReplaceKey(t *testing.T) (string, replacedKey) {
	t.Helper()
	ctx := t.Context()
	env.svc.confirmTimeout = time.Minute // making two keys takes seconds on a busy machine
	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	confirmed, err := env.svc.vault.CreateKey(ctx, testOwner, inheritvault.SecretKindPassword, []byte(testOwnerPassword))
	if err != nil {
		t.Fatal(err)
	}
	confirmed.Close()
	if _, _, err := env.svc.vault.ResetKey(ctx, testOwner); err != nil {
		t.Fatal(err)
	}
	current, err := env.svc.vault.CreateKey(ctx, testOwner, inheritvault.SecretKindPassword, []byte(testOwnerPassword))
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	return id, replacedKey{confirmation{publicKey: confirmed.PublicKey, keyVersion: confirmed.KeyVersion}, current.PublicKey}
}
