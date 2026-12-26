package upload

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	json "encoding/json/v2"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/inheritvault"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"entgo.io/ent"
	"github.com/fasthttp/websocket"
)

const (
	testVaultPIN  = "my-vault-pin"
	testOtherPIN  = "other-vault-pin"
	rewrapAction  = "inherit.vault.key.rewrap"
	testChangedPW = "changed-pass-2"
)

func movePIN(oldPassword, pin string) map[string]any {
	return map[string]any{"previous_password": oldPassword, "vault_pin": pin}
}

func pinOnly(pin string) map[string]any { return map[string]any{"vault_pin": pin} }

// newPIN makes a key for an identity without a password.
func newPIN(pin string) map[string]any { return map[string]any{"vault_pin": pin, "create_key": true} }

// newPINWith is newPIN for an identity with a password.
func newPINWith(password, pin string) map[string]any {
	body := newPIN(pin)
	body["password"] = password
	return body
}

func (env *inheritTestEnv) reveal(entryID string, body map[string]any) apiResult {
	env.t.Helper()
	return env.call(testOwner, "POST", entryPath(entryID)+"/reveal", body)
}

func (env *inheritTestEnv) resetVault(password string) apiResult {
	env.t.Helper()
	return env.call(testOwner, "POST", "/api/inherit/vault/key/reset", map[string]any{"confirm": true, "password": password})
}

func (env *inheritTestEnv) keyInfo() *inheritvault.KeyInfo {
	env.t.Helper()
	info, err := env.svc.vault.KeyInfo(context.Background(), testOwner)
	if err != nil {
		env.t.Fatal(err)
	}
	return info
}

// expectCode checks a refusal by status and code.
func expectCode(t *testing.T, what string, res apiResult, p *apiProblem) {
	t.Helper()
	if res.Status != p.Status || res.code() != p.Code {
		t.Fatalf("%s = %d %s, want %d %s", what, res.Status, res.Raw, p.Status, p.Code)
	}
}

func expectOK(t *testing.T, what string, res apiResult) {
	t.Helper()
	if res.Status != http.StatusOK {
		t.Fatalf("%s = %d %s", what, res.Status, res.Raw)
	}
}

// kratosDown makes every identity call fail: what still works does not
// depend on Kratos.
func kratosDown(env *inheritTestEnv) *identityFaults {
	f := installIdentityFaults(env)
	f.emailErr.Store(true)
	f.hasPwErr.Store(true)
	f.verifyErr.Store(true)
	return f
}

// The password that opens the key and a new PIN in one request move the key
// to the PIN, without Kratos and also after the Toolbox password changed. The
// request can be repeated, and the password is no longer accepted afterwards.
func TestOldPasswordAndNewPINMoveTheKey(t *testing.T) {
	env := newInheritTestEnv(t)
	_, job := env.runToSuccess()
	entryID := job["vault_entry_id"].(string)
	env.password[testOwner] = testChangedPW
	kratosDown(env)
	before := env.keyInfo()

	expectCode(t, "PIN without the old password", env.reveal(entryID, pinOnly(testVaultPIN)), errPasswordRequired)
	expectCode(t, "the current password as the old one", env.reveal(entryID, movePIN(testChangedPW, testVaultPIN)), errPreviousPwInvalid)
	expectCode(t, "a short PIN", env.reveal(entryID, movePIN(testOwnerPassword, strings.Repeat("p", vaultPINMinLen-1))), errPINFormat)
	expectCode(t, "a long PIN", env.reveal(entryID, movePIN(testOwnerPassword, strings.Repeat("p", vaultPINMaxLen+1))), errPINFormat)
	if info := env.keyInfo(); info.SecretKind != inheritvault.SecretKindPassword || !info.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("a refused request changed the key: %+v", info)
	}
	if n := env.auditCount(rewrapAction, "success") + env.auditCount(rewrapAction, "failure"); n != 0 {
		t.Fatalf("refused requests wrote %d key change entries", n)
	}

	res := env.reveal(entryID, movePIN(testOwnerPassword, testVaultPIN))
	expectOK(t, "move", res)
	if res.data()["inherit_id"] != testIssuedID {
		t.Fatalf("the moving request did not answer with the code: %s", res.Raw)
	}
	if info := env.keyInfo(); info.SecretKind != inheritvault.SecretKindPIN || info.KeyVersion != before.KeyVersion {
		t.Fatalf("key after the move = %+v", info)
	}
	if env.redis.Exists(unlockAttemptPrefix + testOwner) {
		t.Fatal("the successful move did not clear the attempt counter")
	}

	expectOK(t, "the same request again", env.reveal(entryID, movePIN(testOwnerPassword, testVaultPIN)))
	expectOK(t, "PIN alone", env.reveal(entryID, pinOnly(testVaultPIN)))
	expectCode(t, "a second tab with another PIN", env.reveal(entryID, movePIN(testOwnerPassword, testOtherPIN)), errPINInvalid)
	expectCode(t, "an old tab with the password", env.reveal(entryID, map[string]any{"password": testChangedPW}), errPINRequired)

	rows := env.db.SystemLog.Query().Where(systemlog.ActionEQ(rewrapAction)).AllX(context.Background())
	if len(rows) != 1 || rows[0].Result != systemlog.ResultSuccess ||
		rows[0].Metadata["secret_kind"] != "pin" || rows[0].Metadata["previous_secret_kind"] != "password" ||
		rows[0].ActorUserID == nil || *rows[0].ActorUserID != testOwner {
		t.Fatalf("system log entries of the move = %+v", rows)
	}
	env.expectNoSecrets(testOwnerPassword, testChangedPW, testVaultPIN, testOtherPIN)
}

// expectNoSecrets looks for the secrets in the system log and in Redis, key
// names and string values alike.
func (env *inheritTestEnv) expectNoSecrets(secrets ...string) {
	env.t.Helper()
	var places []string
	for _, row := range env.db.SystemLog.Query().AllX(context.Background()) {
		places = append(places, fmt.Sprintf("%+v %v", row, row.Metadata))
	}
	for _, key := range env.redis.Keys() {
		value, _ := env.redis.Get(key)
		places = append(places, key+"="+value)
	}
	for _, place := range places {
		for _, secret := range secrets {
			if strings.Contains(place, secret) {
				env.t.Fatalf("%q found in %q", secret, place)
			}
		}
	}
}

// With another master key the old password cannot open the key either. The
// move must not call it wrong, change the key or use up an attempt.
func TestMoveWithAnotherMasterKeyIsNotBlamedOnThePassword(t *testing.T) {
	env := newInheritTestEnv(t)
	_, job := env.runToSuccess()
	entryID := job["vault_entry_id"].(string)
	right, before := env.svc.vault, env.keyInfo()
	other, err := inheritvault.NewMasterKey(bytes.Repeat([]byte{77}, 32), right.Master().Version())
	if err != nil {
		t.Fatal(err)
	}
	env.svc.vault = inheritvault.NewStore(env.vaultClient, env.svc.redis, other)
	for range unlockAttemptLimit + 1 {
		env.redis.Del(unlockWorkPrefix + testOwner)
		expectCode(t, "move with another master key", env.reveal(entryID, movePIN(testOwnerPassword, testVaultPIN)), errVaultUnavailable)
	}
	if n := env.auditCount(rewrapAction, "success") + env.auditCount(rewrapAction, "failure"); n != 0 {
		t.Fatalf("a refused move wrote %d key change entries", n)
	}
	env.svc.vault = right
	env.redis.Del(unlockWorkPrefix + testOwner)
	if info := env.keyInfo(); info.SecretKind != inheritvault.SecretKindPassword || !info.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("a refused move changed the key: %+v", info)
	}
	expectOK(t, "move with the right master key", env.reveal(entryID, movePIN(testOwnerPassword, testVaultPIN)))
}

func TestReissueMovesTheKeyToAPIN(t *testing.T) {
	env := newInheritTestEnv(t)
	_, job := env.runToSuccess()
	entryID := job["vault_entry_id"].(string)
	kratosDown(env)
	body := movePIN(testOwnerPassword, testVaultPIN)
	body["new_password_mode"] = newPasswordModeReuse
	expectOK(t, "reissue", env.call(testOwner, "POST", entryPath(entryID)+"/reissue", body))
	if info := env.keyInfo(); info.SecretKind != inheritvault.SecretKindPIN {
		t.Fatalf("key after reissue = %+v", info)
	}
	// The code sealed after the move opens with the PIN as well.
	expectOK(t, "reveal", env.reveal(entryID, pinOnly(testVaultPIN)))
}

// Wrong old passwords use up the same attempts as every other wrong secret,
// and the right one does not help any more once they are gone.
func TestWrongOldPasswordsAreLimited(t *testing.T) {
	env := newInheritTestEnv(t)
	_, job := env.runToSuccess()
	entryID := job["vault_entry_id"].(string)
	expectCode(t, "wrong password", env.reveal(entryID, map[string]any{"password": "wrong"}), errPasswordInvalid)
	for range unlockAttemptLimit - 1 {
		expectCode(t, "wrong old password", env.reveal(entryID, movePIN("wrong", testVaultPIN)), errPreviousPwInvalid)
	}
	if got, _ := env.redis.Get(unlockAttemptPrefix + testOwner); got != strconv.Itoa(unlockAttemptLimit) {
		t.Fatalf("attempts = %q", got)
	}
	// Only the attempt limit is left to refuse the next request.
	env.redis.Del(unlockWorkPrefix + testOwner)
	expectCode(t, "right old password over the limit", env.reveal(entryID, movePIN(testOwnerPassword, testVaultPIN)), errUnlockRateLimited)
	if info := env.keyInfo(); info.SecretKind != inheritvault.SecretKindPassword {
		t.Fatalf("key changed over the limit: %+v", info)
	}
	env.redis.Del(unlockAttemptPrefix + testOwner)
	expectOK(t, "after the window", env.reveal(entryID, movePIN(testOwnerPassword, testVaultPIN)))
}

// A request that carries the password and does not ask for a new key keeps its
// meaning, whatever PIN it sends: the key stays password based.
func TestPasswordFormatIsUnchanged(t *testing.T) {
	env := newInheritTestEnv(t)
	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	res := env.call(testOwner, "POST", "/api/inherit/jobs/"+id+"/confirm", map[string]any{"password": testOwnerPassword, "vault_pin": testVaultPIN})
	if res.Status != http.StatusAccepted {
		t.Fatalf("confirm = %d %s", res.Status, res.Raw)
	}
	entryID := env.waitStatus(id, "succeeded")["vault_entry_id"].(string)
	expectKind := func(what string) {
		t.Helper()
		if info := env.keyInfo(); info.SecretKind != inheritvault.SecretKindPassword {
			t.Fatalf("%s: key = %+v", what, info)
		}
	}
	expectKind("create")
	expectOK(t, "unlock", env.reveal(entryID, map[string]any{"password": testOwnerPassword, "vault_pin": testVaultPIN}))
	expectKind("unlock")
	env.password[testOwner] = testChangedPW
	expectOK(t, "carry over", env.reveal(entryID, map[string]any{"password": testChangedPW, "previous_password": testOwnerPassword, "vault_pin": testVaultPIN}))
	expectKind("carry over")
	expectOK(t, "after the carry over", env.reveal(entryID, map[string]any{"password": testChangedPW}))
}

// createPINKey runs a job of an owner with a Toolbox password who chooses a
// PIN for the new key, and returns the vault entry.
func (env *inheritTestEnv) createPINKey(pin string) string {
	env.t.Helper()
	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	if res := env.call(testOwner, "POST", "/api/inherit/jobs/"+id+"/confirm", newPINWith(testOwnerPassword, pin)); res.Status != http.StatusAccepted {
		env.t.Fatalf("confirm = %d %s", res.Status, res.Raw)
	}
	return env.waitStatus(id, "succeeded")["vault_entry_id"].(string)
}

// An owner with a Toolbox password can choose a PIN for a new key, together
// with that password: their session alone is not enough. Kratos checks it, and
// a wrong one is an attempt like every other wrong secret.
func TestPasswordIdentityCanCreateAPINKey(t *testing.T) {
	env := newInheritTestEnv(t)
	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	confirm := "/api/inherit/jobs/" + id + "/confirm"
	attempts := func(want string) {
		t.Helper()
		if got, _ := env.redis.Get(unlockAttemptPrefix + testOwner); got != want {
			t.Fatalf("attempts = %q, want %q", got, want)
		}
	}
	expectCode(t, "session alone", env.call(testOwner, "POST", confirm, newPIN(testVaultPIN)), errPasswordRequired)
	expectCode(t, "wrong password", env.call(testOwner, "POST", confirm, newPINWith("wrong", testVaultPIN)), errPasswordInvalid)
	expectCode(t, "the PIN as the password", env.call(testOwner, "POST", confirm, newPINWith(testVaultPIN, testVaultPIN)), errPasswordInvalid)
	expectCode(t, "short PIN", env.call(testOwner, "POST", confirm, newPINWith(testOwnerPassword, "short")), errPINFormat)
	attempts("4")
	env.redis.Set(unlockAttemptPrefix+testOwner, strconv.Itoa(unlockAttemptLimit))
	expectCode(t, "right password over the limit", env.call(testOwner, "POST", confirm, newPINWith(testOwnerPassword, testVaultPIN)), errUnlockRateLimited)
	if _, err := env.svc.vault.KeyInfo(context.Background(), testOwner); !errors.Is(err, inheritvault.ErrNoKey) {
		t.Fatalf("key after refused confirmations: %v", err)
	}
	env.redis.Del(unlockAttemptPrefix + testOwner)

	if res := env.call(testOwner, "POST", confirm, newPINWith(testOwnerPassword, testVaultPIN)); res.Status != http.StatusAccepted {
		t.Fatalf("confirm = %d %s", res.Status, res.Raw)
	}
	entryID := env.waitStatus(id, "succeeded")["vault_entry_id"].(string)
	if info := env.keyInfo(); info.SecretKind != inheritvault.SecretKindPIN {
		t.Fatalf("key = %+v", info)
	}
	expectOK(t, "reveal", env.reveal(entryID, pinOnly(testVaultPIN)))
	expectOK(t, "the same body with an existing key", env.reveal(entryID, newPINWith(testOwnerPassword, testVaultPIN)))
	expectCode(t, "create_key does not replace a key", env.reveal(entryID, newPINWith(testOwnerPassword, testOtherPIN)), errPINInvalid)
	rows := env.db.SystemLog.Query().Where(systemlog.ActionEQ("inherit.vault.key.create")).AllX(context.Background())
	if len(rows) != 1 || rows[0].Metadata["secret_kind"] != "pin" {
		t.Fatalf("system log entries of the creation = %+v", rows)
	}
	env.expectNoSecrets(testOwnerPassword, testVaultPIN, testOtherPIN)
}

// An identity without a password has nothing to prove but its session, with or
// without create_key; a password in the body is not asked about.
func TestIdentityWithoutAPasswordCreatesAPINKey(t *testing.T) {
	for name, body := range map[string]map[string]any{
		"create_key":              newPIN(testVaultPIN),
		"PIN alone":               pinOnly(testVaultPIN),
		"a password that is none": newPINWith("anything", testVaultPIN),
	} {
		t.Run(name, func(t *testing.T) {
			env := newInheritTestEnv(t)
			env.identity[testOwner] = false
			id := env.createJob(validJobRequest())
			env.waitStatus(id, "awaiting_confirm")
			if res := env.call(testOwner, "POST", "/api/inherit/jobs/"+id+"/confirm", body); res.Status != http.StatusAccepted {
				t.Fatalf("confirm = %d %s", res.Status, res.Raw)
			}
			entryID := env.waitStatus(id, "succeeded")["vault_entry_id"].(string)
			expectOK(t, "reveal", env.reveal(entryID, pinOnly(testVaultPIN)))
		})
	}
}

// An owner whose password is gone still opens a password based key with the
// password it was made with, by moving it to a PIN, or resets the vault. A
// password that nobody can check must not protect the key from then on.
func TestPasswordKeyOfAnIdentityWithoutAPassword(t *testing.T) {
	keyWithoutPassword := func(t *testing.T) (env *inheritTestEnv, entryID string) {
		env = newInheritTestEnv(t)
		_, job := env.runToSuccess()
		env.identity[testOwner] = false
		delete(env.password, testOwner)
		return env, job["vault_entry_id"].(string)
	}
	t.Run("open", func(t *testing.T) {
		env, entryID := keyWithoutPassword(t)
		before := env.keyInfo()
		expectCode(t, "the old password alone", env.reveal(entryID, ownerPW()), errPasswordInvalid)
		expectCode(t, "an unchecked password for the key", env.reveal(entryID, map[string]any{"password": testChangedPW, "previous_password": testOwnerPassword}), errPasswordInvalid)
		if info := env.keyInfo(); info.SecretKind != inheritvault.SecretKindPassword || !info.UpdatedAt.Equal(before.UpdatedAt) {
			t.Fatalf("a refused request changed the key: %+v", info)
		}
		expectOK(t, "move to a PIN", env.reveal(entryID, movePIN(testOwnerPassword, testVaultPIN)))
		expectOK(t, "PIN alone", env.reveal(entryID, pinOnly(testVaultPIN)))
	})
	t.Run("reset", func(t *testing.T) {
		env, _ := keyWithoutPassword(t)
		reset := env.call(testOwner, "POST", "/api/inherit/vault/key/reset", map[string]any{"confirm": true})
		expectOK(t, "reset without a password", reset)
		if reset.data()["destroyed_entries"] != float64(1) {
			t.Fatalf("reset = %s", reset.Raw)
		}
		if key := env.call(testOwner, "GET", "/api/inherit/vault/key", nil).data(); key["kind"] != "pin" || key["identity_has_password"] != false {
			t.Fatalf("key after the reset = %v", key)
		}
	})
}

// When Kratos cannot say whether there is a password, or whether it is right,
// no key is made: not knowing is not the same as having none.
func TestNoPINKeyWhileKratosIsAway(t *testing.T) {
	for name, fail := range map[string]func(*identityFaults){
		"user lookup":           func(f *identityFaults) { f.emailErr.Store(true) },
		"whether it has one":    func(f *identityFaults) { f.hasPwErr.Store(true) },
		"whether it is correct": func(f *identityFaults) { f.verifyErr.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			env := newInheritTestEnv(t)
			id := env.createJob(validJobRequest())
			env.waitStatus(id, "awaiting_confirm")
			fail(installIdentityFaults(env))
			expectCode(t, "confirm", env.call(testOwner, "POST", "/api/inherit/jobs/"+id+"/confirm", newPINWith(testOwnerPassword, testVaultPIN)), errIdentityUnavailable)
			if name != "whether it is correct" {
				expectCode(t, "confirm without a password", env.call(testOwner, "POST", "/api/inherit/jobs/"+id+"/confirm", newPIN(testVaultPIN)), errIdentityUnavailable)
			}
			if _, err := env.svc.vault.KeyInfo(context.Background(), testOwner); !errors.Is(err, inheritvault.ErrNoKey) {
				t.Fatalf("key = %v", err)
			}
		})
	}
}

// keyNotices waits for the notices about the vault key and returns their
// subjects and texts in the order they were sent.
func (env *inheritTestEnv) keyNotices(want int) (subjects, texts []string) {
	env.t.Helper()
	collect := func() {
		env.mu.Lock()
		defer env.mu.Unlock()
		subjects, texts = nil, nil
		for i, m := range env.mails {
			if strings.HasPrefix(m, testOwner+"@example.com|引继码保险库") {
				subjects = append(subjects, m)
				texts = append(texts, env.mailTexts[i])
			}
		}
	}
	waitFor(env.t, func() bool { collect(); return len(subjects) >= want })
	if len(subjects) != want {
		env.t.Fatalf("notices = %v", subjects)
	}
	return subjects, texts
}

// The owner hears of every key that is made, moved to a PIN or reset, but not
// of a request that was refused or changed nothing.
func TestKeyChangesAreMailedToTheOwner(t *testing.T) {
	env := newInheritTestEnv(t)
	_, job := env.runToSuccess()
	entryID := job["vault_entry_id"].(string)
	subjects, texts := env.keyNotices(1)
	if !strings.Contains(subjects[0], "已启用") || !strings.Contains(texts[0], "您的 Haruki 工具箱密码。") {
		t.Fatalf("notice of a password based key = %v %v", subjects, texts)
	}
	expectCode(t, "refused move", env.reveal(entryID, movePIN("wrong", testVaultPIN)), errPreviousPwInvalid)
	expectCode(t, "refused reset", env.resetVault("wrong"), errPasswordInvalid)
	expectOK(t, "move", env.reveal(entryID, movePIN(testOwnerPassword, testVaultPIN)))
	expectOK(t, "the move again", env.reveal(entryID, movePIN(testOwnerPassword, testVaultPIN)))
	if subjects, _ = env.keyNotices(2); !strings.Contains(subjects[1], "已改用 PIN") {
		t.Fatalf("notice of a move = %v", subjects)
	}
	expectOK(t, "reset", env.resetVault(testOwnerPassword))
	if subjects, texts = env.keyNotices(3); !strings.Contains(subjects[2], "已重置") || !strings.Contains(texts[2], "其中的 1 个条目") {
		t.Fatalf("notice of a reset = %v %v", subjects, texts)
	}
	expectOK(t, "reset of an empty vault", env.resetVault(testOwnerPassword))
	env.createPINKey(testVaultPIN)
	if subjects, texts = env.keyNotices(4); !strings.Contains(subjects[3], "已启用") || !strings.Contains(texts[3], "刚刚设置的保险库 PIN。") {
		t.Fatalf("notice of a PIN based key = %v %v", subjects, texts)
	}
	for _, text := range texts {
		for _, secret := range []string{testOwnerPassword, testVaultPIN, testIssuedID, testGameCredential} {
			if strings.Contains(text, secret) {
				t.Fatalf("a notice holds %q", secret)
			}
		}
	}
}

// A mail server that does not answer keeps no request waiting, and nothing is
// undone for it.
func TestKeyChangesDoNotWaitForTheMail(t *testing.T) {
	env := newInheritTestEnv(t)
	hang := make(chan struct{})
	t.Cleanup(func() { close(hang) })
	env.svc.sendMail = func(string, harukiSMTP.Message) { <-hang }
	entryID := env.createPINKey(testVaultPIN)
	expectOK(t, "reveal", env.reveal(entryID, pinOnly(testVaultPIN)))
	expectOK(t, "reset", env.resetVault(testOwnerPassword))
	if _, err := env.svc.vault.KeyInfo(context.Background(), testOwner); !errors.Is(err, inheritvault.ErrNoKey) {
		t.Fatalf("key after the reset: %v", err)
	}
}

// A page that does not know that the key is gone sends a PIN it asked for
// once. That must not become the PIN of a new key.
func TestPINWithoutCreateKeyDoesNotCreateAKey(t *testing.T) {
	env := newInheritTestEnv(t)
	env.createPINKey(testVaultPIN)
	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	expectOK(t, "reset in another tab", env.resetVault(testOwnerPassword))
	confirm := "/api/inherit/jobs/" + id + "/confirm"
	expectCode(t, "PIN", env.call(testOwner, "POST", confirm, pinOnly("my-vault-pin-typo")), errPasswordRequired)
	expectCode(t, "PIN and old password", env.call(testOwner, "POST", confirm, movePIN(testOwnerPassword, "my-vault-pin-typo")), errPasswordRequired)
	if _, err := env.svc.vault.KeyInfo(context.Background(), testOwner); !errors.Is(err, inheritvault.ErrNoKey) {
		t.Fatalf("key after refused confirmations: %v", err)
	}
	if res := env.call(testOwner, "POST", confirm, newPINWith(testOwnerPassword, testVaultPIN)); res.Status != http.StatusAccepted {
		t.Fatalf("confirm with create_key = %d %s", res.Status, res.Raw)
	}
	env.waitStatus(id, "succeeded")
}

// Unlocking with the PIN renews the unlock attempts but not those of the
// reset password: they are different secrets.
func TestPINUnlockDoesNotRenewResetAttempts(t *testing.T) {
	env := newInheritTestEnv(t)
	entryID := env.createPINKey(testVaultPIN)
	for range unlockAttemptLimit - 1 {
		expectCode(t, "wrong reset password", env.resetVault("wrong"), errPasswordInvalid)
	}
	expectOK(t, "reveal", env.reveal(entryID, pinOnly(testVaultPIN)))
	if env.redis.Exists(unlockAttemptPrefix + testOwner) {
		t.Fatal("the reveal did not renew the unlock attempts")
	}
	expectCode(t, "last wrong reset password", env.resetVault("wrong"), errPasswordInvalid)
	expectOK(t, "reveal", env.reveal(entryID, pinOnly(testVaultPIN)))
	expectCode(t, "wrong reset password over the limit", env.resetVault("wrong"), errUnlockRateLimited)
	expectCode(t, "right reset password over the limit", env.resetVault(testOwnerPassword), errUnlockRateLimited)
	expectOK(t, "reveal at the reset limit", env.reveal(entryID, pinOnly(testVaultPIN)))

	env.redis.FastForward(unlockAttemptWindow)
	expectOK(t, "reset after the window", env.resetVault(testOwnerPassword))
}

// Wrong passwords of an unlock and of a reset add up.
func TestUnlockAndResetPasswordsShareTheLimit(t *testing.T) {
	env := newInheritTestEnv(t)
	_, job := env.runToSuccess()
	entryID := job["vault_entry_id"].(string)
	for range unlockAttemptLimit / 2 {
		expectCode(t, "wrong password", env.reveal(entryID, map[string]any{"password": "wrong"}), errPasswordInvalid)
		expectCode(t, "wrong reset password", env.resetVault("wrong"), errPasswordInvalid)
	}
	expectCode(t, "reset over the limit", env.resetVault(testOwnerPassword), errUnlockRateLimited)
	expectCode(t, "reveal over the limit", env.reveal(entryID, map[string]any{"password": testOwnerPassword}), errUnlockRateLimited)
}

// confirmWS sends a confirm command with the given unlock fields and returns
// the reply.
func confirmWS(t *testing.T, conn *websocket.Conn, unlock map[string]any) wsMessage {
	t.Helper()
	msg := map[string]any{"type": "confirm"}
	maps.Copy(msg, unlock)
	body, err := json.Marshal(msg)
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, body); err != nil {
		t.Fatal(err)
	}
	return readWS(t, conn)
}

// The confirm step takes the PIN format too, over HTTP and over the socket.
func TestConfirmMovesTheKeyToAPIN(t *testing.T) {
	t.Run("http", func(t *testing.T) {
		env := newInheritTestEnv(t)
		env.runToSuccess()
		id := env.createJob(validJobRequest())
		env.waitStatus(id, "awaiting_confirm")
		kratosDown(env)
		confirm := "/api/inherit/jobs/" + id + "/confirm"
		expectCode(t, "wrong old password", env.call(testOwner, "POST", confirm, movePIN("wrong", testVaultPIN)), errPreviousPwInvalid)
		if res := env.call(testOwner, "POST", confirm, movePIN(testOwnerPassword, testVaultPIN)); res.Status != http.StatusAccepted {
			t.Fatalf("confirm = %d %s", res.Status, res.Raw)
		}
		entryID := env.waitStatus(id, "succeeded")["vault_entry_id"].(string)
		expectOK(t, "reveal", env.reveal(entryID, pinOnly(testVaultPIN)))
	})
	t.Run("websocket", func(t *testing.T) {
		env := newInheritTestEnv(t)
		env.runToSuccess()
		id := env.createJob(validJobRequest())
		env.waitStatus(id, "awaiting_confirm")
		conn := dialJobWS(t, env, wsTestServer(t, env), id, "")
		if first := readWS(t, conn); first.Type != "snapshot" || *first.Job.Unlock != (jobUnlock{Kind: "password", Initialized: true}) {
			t.Fatalf("first frame = %+v", first)
		}
		if ack := confirmWS(t, conn, movePIN(testOwnerPassword, testVaultPIN)); ack.Type != "ack" || *ack.Job.Unlock != (jobUnlock{Kind: "pin", Initialized: true}) {
			t.Fatalf("ack = %+v", ack)
		}
		entryID := env.waitStatus(id, "succeeded")["vault_entry_id"].(string)
		expectOK(t, "reveal", env.reveal(entryID, pinOnly(testVaultPIN)))
	})
}

// The socket creates a PIN based key like the HTTP call does: only when the
// command says that the PIN was chosen for it and proves the password.
func TestWebSocketConfirmCreatesAPINKey(t *testing.T) {
	env := newInheritTestEnv(t)
	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	conn := dialJobWS(t, env, wsTestServer(t, env), id, "")
	if first := readWS(t, conn); first.Type != "snapshot" || *first.Job.Unlock != (jobUnlock{Kind: "password"}) {
		t.Fatalf("first frame = %+v", first)
	}
	for _, tc := range []struct {
		body map[string]any
		want *apiProblem
	}{
		{pinOnly(testVaultPIN), errPasswordRequired},
		{map[string]any{"vault_pin": testVaultPIN, "create_key": false}, errPasswordRequired},
		{newPIN(testVaultPIN), errPasswordRequired},
		{newPINWith("wrong", testVaultPIN), errPasswordInvalid},
	} {
		if reply := confirmWS(t, conn, tc.body); reply.Type != "error" || reply.Action != "confirm" || reply.Code != tc.want.Code {
			t.Fatalf("reply to %v = %+v", tc.body, reply)
		}
	}
	if _, err := env.svc.vault.KeyInfo(context.Background(), testOwner); !errors.Is(err, inheritvault.ErrNoKey) {
		t.Fatalf("key after the refused commands: %v", err)
	}
	ack := confirmWS(t, conn, newPINWith(testOwnerPassword, testVaultPIN))
	if ack.Type != "ack" || ack.Action != "confirm" || *ack.Job.Unlock != (jobUnlock{Kind: "pin", Initialized: true}) {
		t.Fatalf("reply with create_key = %+v", ack)
	}
	entryID := env.waitStatus(id, "succeeded")["vault_entry_id"].(string)
	if info := env.keyInfo(); info.SecretKind != inheritvault.SecretKindPIN {
		t.Fatalf("key = %+v", info)
	}
	expectOK(t, "reveal", env.reveal(entryID, pinOnly(testVaultPIN)))
}

// The accepted confirmation leaves the kind of the key it created, moved or
// opened in the snapshot: in its answer, in later ones and in the stored
// record.
func TestConfirmUpdatesTheUnlockHint(t *testing.T) {
	password, pin := inheritvault.SecretKindPassword, inheritvault.SecretKindPIN
	for name, tc := range map[string]struct {
		hasKey   bool
		meantime func(*inheritTestEnv)
		confirm  map[string]any
		kind     string
	}{
		"create with the password": {confirm: ownerPW(), kind: password},
		"create with a PIN":        {confirm: newPINWith(testOwnerPassword, testVaultPIN), kind: pin},
		"open with the password":   {hasKey: true, confirm: ownerPW(), kind: password},
		"move to a PIN":            {hasKey: true, confirm: movePIN(testOwnerPassword, testVaultPIN), kind: pin},
		"moved in another tab": {hasKey: true, meantime: func(env *inheritTestEnv) {
			entryID := env.vaultEntries(testOwner)[0].(map[string]any)["id"].(string)
			expectOK(env.t, "move in another tab", env.reveal(entryID, movePIN(testOwnerPassword, testVaultPIN)))
		}, confirm: pinOnly(testVaultPIN), kind: pin},
	} {
		t.Run(name, func(t *testing.T) {
			env := newInheritTestEnv(t)
			if tc.hasKey {
				env.runToSuccess()
			}
			expectHint := func(what string, job map[string]any, kind string, initialized bool) {
				t.Helper()
				if hint, _ := job["unlock"].(map[string]any); hint["kind"] != kind || hint["initialized"] != initialized {
					t.Fatalf("%s: unlock = %v", what, job["unlock"])
				}
			}
			id := env.createJob(validJobRequest())
			expectHint("before", env.waitStatus(id, "awaiting_confirm"), password, tc.hasKey)
			if tc.meantime != nil {
				tc.meantime(env)
			}
			res := env.call(testOwner, "POST", "/api/inherit/jobs/"+id+"/confirm", tc.confirm)
			if res.Status != http.StatusAccepted {
				t.Fatalf("confirm = %d %s", res.Status, res.Raw)
			}
			expectHint("answer", res.data(), tc.kind, true)
			expectHint("finished job", env.waitStatus(id, "succeeded"), tc.kind, true)
			stored, err := env.svc.jobs.load(context.Background(), id)
			if err != nil || *stored.Unlock != (jobUnlock{Kind: tc.kind, Initialized: true}) {
				t.Fatalf("stored job: unlock = %+v, %v", stored.Unlock, err)
			}
		})
	}
}

// Two tabs send different PINs at the same moment: one of them wins, and the
// key opens with the PIN of the request that was accepted.
func TestConcurrentMovesHaveOneWinner(t *testing.T) {
	env := newInheritTestEnv(t)
	env.runToSuccess()
	pins := []string{testVaultPIN, testOtherPIN}
	problems := make([]*apiProblem, len(pins))
	var wg sync.WaitGroup
	for i, pin := range pins {
		wg.Go(func() {
			u, _, p := env.svc.unlockVault(context.Background(), requestMeta{UserID: testOwner}, unlockInput{PreviousPassword: testOwnerPassword, VaultPIN: pin}, false)
			u.Close()
			problems[i] = p
		})
	}
	wg.Wait()
	winner := -1
	for i, p := range problems {
		switch p {
		case nil:
			if winner >= 0 {
				t.Fatal("both moves were accepted")
			}
			winner = i
		case errUnlockRateLimited, errPINInvalid, errStoreUnavailable:
		default:
			t.Fatalf("losing move = %v", p)
		}
	}
	if winner < 0 {
		t.Fatalf("no move was accepted: %v", problems)
	}
	u, err := env.svc.vault.Unlock(context.Background(), testOwner, []byte(pins[winner]))
	if err != nil || u.SecretKind != inheritvault.SecretKindPIN {
		t.Fatalf("unlock with the accepted PIN = %+v, %v", u, err)
	}
	u.Close()
	if n := env.auditCount(rewrapAction, "success"); n != 1 {
		t.Fatalf("%d system log entries for one key change", n)
	}
}

// onNextKeyWrite replaces the next write to the vault key table by fn, which
// gets the real write as an argument.
func (env *inheritTestEnv) onNextKeyWrite(fn func(write func() (postgresql.Value, error)) (postgresql.Value, error)) {
	var armed atomic.Bool
	armed.Store(true)
	env.vaultClient.InheritVaultKey.Use(func(next postgresql.Mutator) postgresql.Mutator {
		return postgresql.MutateFunc(func(ctx context.Context, m postgresql.Mutation) (postgresql.Value, error) {
			write := func() (postgresql.Value, error) { return next.Mutate(ctx, m) }
			if armed.CompareAndSwap(true, false) {
				return fn(write)
			}
			return write()
		})
	})
}

// Without the Redis lease the database still lets only one move through. The
// loser is told to repeat, and the repeat sees the new state.
func TestMoveThatLosesTheDatabaseRaceCanBeRepeated(t *testing.T) {
	env := newInheritTestEnv(t)
	_, job := env.runToSuccess()
	entryID := job["vault_entry_id"].(string)
	env.onNextKeyWrite(func(write func() (postgresql.Value, error)) (postgresql.Value, error) {
		u, err := env.svc.vault.RewrapToPIN(context.Background(), testOwner, []byte(testOwnerPassword), []byte(testOtherPIN))
		if err != nil {
			t.Errorf("the other move: %v", err)
		}
		u.Close()
		return write()
	})
	expectCode(t, "losing move", env.reveal(entryID, movePIN(testOwnerPassword, testVaultPIN)), errStoreUnavailable)
	expectCode(t, "repeat", env.reveal(entryID, movePIN(testOwnerPassword, testVaultPIN)), errPINInvalid)
	expectOK(t, "the accepted PIN", env.reveal(entryID, pinOnly(testOtherPIN)))
}

// The same for a changed password that loses the race against a move: it is
// not stored next to the PIN, and the repeat learns that a PIN is needed.
func TestCarryOverThatLosesTheDatabaseRaceCanBeRepeated(t *testing.T) {
	env := newInheritTestEnv(t)
	_, job := env.runToSuccess()
	entryID := job["vault_entry_id"].(string)
	env.password[testOwner] = testChangedPW
	env.onNextKeyWrite(func(write func() (postgresql.Value, error)) (postgresql.Value, error) {
		u, err := env.svc.vault.RewrapToPIN(context.Background(), testOwner, []byte(testOwnerPassword), []byte(testOtherPIN))
		if err != nil {
			t.Errorf("the move: %v", err)
		}
		u.Close()
		return write()
	})
	carryOver := map[string]any{"password": testChangedPW, "previous_password": testOwnerPassword}
	expectCode(t, "losing carry over", env.reveal(entryID, carryOver), errStoreUnavailable)
	if n := env.auditCount(rewrapAction, "success"); n != 0 {
		t.Fatalf("%d system log entries for a change that was not stored", n)
	}
	expectCode(t, "repeat", env.reveal(entryID, carryOver), errPINRequired)
	expectOK(t, "the accepted PIN", env.reveal(entryID, pinOnly(testOtherPIN)))
}

// The move can also come earlier, before the carry over reads the key, and to
// a PIN that equals the old password. The key then opens with the old
// password, but it must not be protected by the new one: it is marked as PIN
// based, and its owner would type the PIN.
func TestCarryOverDoesNotReplaceAPIN(t *testing.T) {
	env := newInheritTestEnv(t)
	_, job := env.runToSuccess()
	entryID := job["vault_entry_id"].(string)
	env.password[testOwner] = testChangedPW
	verify, moved := env.svc.verifyPassword, false
	env.svc.verifyPassword = func(ctx context.Context, identityID, password string) error {
		if !moved {
			moved = true
			u, err := env.svc.vault.RewrapToPIN(ctx, testOwner, []byte(testOwnerPassword), []byte(testOwnerPassword))
			if err != nil {
				t.Errorf("the move: %v", err)
			}
			u.Close()
		}
		return verify(ctx, identityID, password)
	}
	carryOver := map[string]any{"password": testChangedPW, "previous_password": testOwnerPassword}
	expectCode(t, "late carry over", env.reveal(entryID, carryOver), errStoreUnavailable)
	if n := env.auditCount(rewrapAction, "success"); n != 0 {
		t.Fatalf("%d system log entries for a change that was not stored", n)
	}
	expectCode(t, "repeat", env.reveal(entryID, carryOver), errPINRequired)
	expectOK(t, "the PIN", env.reveal(entryID, pinOnly(testOwnerPassword)))
}

// A key that was stored always gets its system log entry, whatever happens to
// the server in the next moment. Here the key table cannot be read any more
// from then on.
func TestStoredKeyChangesAreLogged(t *testing.T) {
	const createAction = "inherit.vault.key.create"
	for name, tc := range map[string]struct {
		hasKey bool
		in     unlockInput
		action string
	}{
		"create":              {false, unlockInput{Password: testOwnerPassword}, createAction},
		"create with a PIN":   {false, unlockInput{Password: testOwnerPassword, VaultPIN: testVaultPIN, CreateKey: true}, createAction},
		"carry over":          {true, unlockInput{Password: testChangedPW, PreviousPassword: testOwnerPassword}, rewrapAction},
		"move to a vault PIN": {true, unlockInput{PreviousPassword: testOwnerPassword, VaultPIN: testVaultPIN}, rewrapAction},
	} {
		t.Run(name, func(t *testing.T) {
			env := newInheritTestEnv(t)
			if tc.hasKey {
				env.runToSuccess()
				env.password[testOwner] = testChangedPW
			}
			var stored atomic.Bool
			env.vaultClient.InheritVaultKey.Use(func(next postgresql.Mutator) postgresql.Mutator {
				return postgresql.MutateFunc(func(ctx context.Context, m postgresql.Mutation) (postgresql.Value, error) {
					v, err := next.Mutate(ctx, m)
					stored.Store(err == nil)
					return v, err
				})
			})
			env.vaultClient.InheritVaultKey.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
				return ent.QuerierFunc(func(ctx context.Context, q ent.Query) (ent.Value, error) {
					if stored.Load() {
						return nil, errors.New("connection lost")
					}
					return next.Query(ctx, q)
				})
			}))
			before := env.auditCount(tc.action, "success")
			u, _, p := env.svc.unlockVault(context.Background(), requestMeta{UserID: testOwner}, tc.in, true)
			if p != nil || !stored.Load() {
				t.Fatalf("unlock = %v (stored %v)", p, stored.Load())
			}
			u.Close()
			if n := env.auditCount(tc.action, "success") - before; n != 1 {
				t.Fatalf("%d system log entries for one stored change", n)
			}
		})
	}
}

// The change is stored but its answer never arrives: the system log keeps a
// trace of it, and the same request goes on where it stopped.
func TestKeyChangesWithALostDatabaseAnswer(t *testing.T) {
	const createAction = "inherit.vault.key.create"
	for name, tc := range map[string]struct {
		hasKey   bool
		in       unlockInput
		action   string
		metadata map[string]any
		kind     string
	}{
		"create": {
			false, unlockInput{Password: testOwnerPassword}, createAction,
			map[string]any{"secret_kind": "password"}, inheritvault.SecretKindPassword,
		},
		"create with a PIN": {
			false, unlockInput{Password: testOwnerPassword, VaultPIN: testVaultPIN, CreateKey: true}, createAction,
			map[string]any{"secret_kind": "pin"}, inheritvault.SecretKindPIN,
		},
		"carry over": {
			true, unlockInput{Password: testChangedPW, PreviousPassword: testOwnerPassword}, rewrapAction,
			map[string]any{}, inheritvault.SecretKindPassword,
		},
		"move to a vault PIN": {
			true, unlockInput{PreviousPassword: testOwnerPassword, VaultPIN: testVaultPIN}, rewrapAction,
			map[string]any{"secret_kind": "pin", "previous_secret_kind": "password"}, inheritvault.SecretKindPIN,
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newInheritTestEnv(t)
			if tc.hasKey {
				env.runToSuccess()
				env.password[testOwner] = testChangedPW
			}
			logged := func() []*postgresql.SystemLog {
				return env.db.SystemLog.Query().Where(systemlog.ActionEQ(tc.action)).Order(systemlog.ByID()).AllX(context.Background())
			}
			before := len(logged())
			env.onNextKeyWrite(func(write func() (postgresql.Value, error)) (postgresql.Value, error) {
				if _, err := write(); err != nil {
					t.Errorf("write: %v", err)
				}
				return nil, errors.New("connection lost")
			})
			unlock := func() (*inheritvault.Unlocked, unlockResult, *apiProblem) {
				return env.svc.unlockVault(context.Background(), requestMeta{UserID: testOwner}, tc.in, true)
			}
			if _, _, p := unlock(); p == nil || p.Status != http.StatusInternalServerError || p.Code != codeInternal {
				t.Fatalf("lost answer = %v", p)
			}
			tc.metadata["reason"] = "internal_error"
			rows := logged()[before:]
			if len(rows) != 1 || rows[0].Result != systemlog.ResultFailure || !maps.Equal(rows[0].Metadata, tc.metadata) {
				t.Fatalf("system log entries of a change with an unknown result = %+v", rows)
			}
			u, res, p := unlock()
			if p != nil || res.created || res.rewrapped || u.SecretKind != tc.kind {
				t.Fatalf("repeat = %+v, %+v, %v", u, res, p)
			}
			u.Close()
			if rows := logged()[before:]; len(rows) != 1 {
				t.Fatalf("system log entries after the repeat = %+v", rows)
			}
		})
	}
}

// A request that was refused before the write changed nothing, so it leaves
// no entry of a change with an unknown result.
func TestRefusedKeyChangesAreNotLogged(t *testing.T) {
	env := newInheritTestEnv(t)
	env.runToSuccess()
	env.password[testOwner] = testChangedPW
	for name, in := range map[string]unlockInput{
		"carry over":          {Password: testChangedPW, PreviousPassword: "wrong-password"},
		"move to a vault PIN": {PreviousPassword: "wrong-password", VaultPIN: testVaultPIN},
	} {
		if _, _, p := env.svc.unlockVault(context.Background(), requestMeta{UserID: testOwner}, in, true); p != errPreviousPwInvalid {
			t.Fatalf("%s = %v", name, p)
		}
	}
	if n := env.auditCount(rewrapAction, "failure") + env.auditCount(rewrapAction, "success"); n != 0 {
		t.Fatalf("%d system log entries for refused changes", n)
	}
}

// A code that has expired does not stop the move: the key is PIN based after
// the unlock step, whatever the endpoint answers then.
func TestKeyMovesEvenWhenTheRequestFailsLater(t *testing.T) {
	env := newInheritTestEnv(t)
	_, job := env.runToSuccess()
	entryID := job["vault_entry_id"].(string)
	env.vaultClient.InheritVaultEntry.UpdateOneID(entryID).SetCodeExpiresAt(time.Now().Add(-time.Hour)).ExecX(context.Background())
	expectCode(t, "expired code", env.reveal(entryID, movePIN(testOwnerPassword, testVaultPIN)), errCodeNotAvailable)
	if key := env.call(testOwner, "GET", "/api/inherit/vault/key", nil); key.data()["kind"] != "pin" || key.data()["initialized"] != true {
		t.Fatalf("key = %s", key.Raw)
	}
}
