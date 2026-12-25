package upload

import (
	"crypto/ecdh"
	"crypto/rand"
	"strings"
	"testing"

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
// new public key from the database on trust: it stops before the code is used.
func TestJobDoesNotSealToAnUnverifiedKey(t *testing.T) {
	env := newInheritTestEnv(t)
	ctx := t.Context()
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
	current.Close()
	rt := env.svc.registry.get(id)
	rt.mu.Lock()
	rt.confirmed = true
	rt.confirmCh <- confirmation{publicKey: confirmed.PublicKey, keyVersion: confirmed.KeyVersion}
	rt.mu.Unlock()
	job := env.waitStatus(id, "failed")
	if env.game.called("execute") || job["code_state"] != "unused" || !strings.Contains(errorMessage(job), codeValidClaim) {
		t.Fatalf("job = %v, calls = %v", job, env.game.calls)
	}
	// The next job works with the new key.
	env.runToSuccess()
}
