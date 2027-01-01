package upload

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/inheritvault"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	harukiSekai "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"

	"github.com/fasthttp/websocket"
	goredis "github.com/redis/go-redis/v9"
)

// codeValidClaim is the wording that says the owner's code can still be used.
const codeValidClaim = "仍然有效"

func (env *inheritTestEnv) confirmJob(id string) {
	env.t.Helper()
	if res := env.call(testOwner, "POST", "/api/inherit/jobs/"+id+"/confirm", ownerPW()); res.Status != http.StatusAccepted {
		env.t.Fatalf("confirm = %d %s", res.Status, res.Raw)
	}
}

func errorMessage(job map[string]any) string {
	e, _ := job["error"].(map[string]any)
	m, _ := e["message"].(string)
	return m
}

// The process is told to stop while the game executes the transfer, and the
// call takes much longer than the ordinary drain: the drain must wait until the
// credential and the new code are stored.
func TestShutdownDuringExecuteWaitsForTheTransfer(t *testing.T) {
	env := newInheritTestEnv(t)
	group := harukiBackground.NewTaskGroup(nil)
	env.svc.runner = group
	executing, answer := make(chan struct{}), make(chan struct{})
	env.game.onExecute = func() { close(executing); <-answer }

	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	env.confirmJob(id)
	<-executing

	const ordinary = time.Second
	drained := make(chan error, 1)
	group.BeginShutdown()
	go func() { drained <- group.Drain(ordinary, time.Now().Add(time.Minute)) }()
	select {
	case err := <-drained:
		t.Fatalf("the drain ended (%v) while the game was executing the transfer", err)
	case <-time.After(ordinary + ordinary/2):
	}
	close(answer)
	if err := <-drained; err != nil {
		t.Fatalf("drain = %v", err)
	}
	job := env.job(id)
	if job["status"] != "succeeded" || job["new_code"] == nil || job["code_state"] != "used" {
		t.Fatalf("job after the drain = %v", job)
	}
	if entries := env.vaultEntries(testOwner); len(entries) != 1 {
		t.Fatalf("vault entries = %v", entries)
	}
}

// Once the process has begun to stop, a confirmed job must not execute, and
// its owner may be told that the code is untouched.
func TestShutdownRefusesToExecute(t *testing.T) {
	env := newInheritTestEnv(t)
	group := harukiBackground.NewTaskGroup(nil)
	env.svc.runner = group
	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	rt := env.svc.registry.get(id)
	key, err := env.svc.vault.CreateKey(t.Context(), testOwner, inheritvault.SecretKindPassword, []byte(testOwnerPassword))
	if err != nil {
		t.Fatal(err)
	}
	group.BeginShutdown()
	env.waitStatus(id, "failed")
	// The same job past its confirmation, as if the signal came right after it.
	// Its goroutine reads rt until the very end, so wait for that.
	ended, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := group.Shutdown(ended); err != nil {
		t.Fatal(err)
	}
	env.redis.Set(inheritActiveKeyPrefix+testOwner, id)
	out := env.svc.runTransferPhase(rt, "en", env.game, testGameUID, confirmation{publicKey: key.PublicKey, keyVersion: key.KeyVersion})
	if env.game.called("execute") || out.code != codeJobInterrupted {
		t.Fatalf("outcome = %+v, calls = %v", out, env.game.calls)
	}
	job := env.job(id)
	if job["code_state"] != "unused" || !strings.Contains(errorMessage(job), codeValidClaim) {
		t.Fatalf("job = %v", job)
	}
	if group.CriticalSections() != 0 {
		t.Fatal("a refused job holds up the shutdown")
	}
}

// failingSetHook fails the job record write that matches.
type failingSetHook struct{ match func(value string) bool }

func (failingSetHook) DialHook(next goredis.DialHook) goredis.DialHook { return next }
func (failingSetHook) ProcessPipelineHook(next goredis.ProcessPipelineHook) goredis.ProcessPipelineHook {
	return next
}
func (h failingSetHook) ProcessHook(next goredis.ProcessHook) goredis.ProcessHook {
	return func(ctx context.Context, cmd goredis.Cmder) error {
		if args := cmd.Args(); cmd.Name() == "set" && len(args) > 2 && strings.HasPrefix(fmt.Sprint(args[1]), inheritJobKeyPrefix) {
			if body, ok := args[2].([]byte); ok && h.match(string(body)) {
				return errors.New("redis refused the write")
			}
		}
		return next(ctx, cmd)
	}
}

// The credential exists only in memory until the vault has it. Nothing may come
// in between, above all no job record write: a Redis that hangs would hold the
// credential back for the length of its timeout.
func TestCredentialIsStoredBeforeAnyJobRecordWrite(t *testing.T) {
	env := newInheritTestEnv(t)
	var answered, stored atomic.Bool
	env.game.onExecute = func() { answered.Store(true) }
	var tooEarly atomic.Int32
	env.svc.redis.AddHook(failingSetHook{match: func(string) bool {
		if answered.Load() && !stored.Load() {
			if env.vaultClient.InheritVaultEntry.Query().CountX(t.Context()) == 0 {
				tooEarly.Add(1)
			} else {
				stored.Store(true)
			}
		}
		return false
	}})
	job := env.confirmAndWait(env.createJob(validJobRequest()), "succeeded", "failed")
	if job["status"] != "succeeded" || !stored.Load() {
		t.Fatalf("job = %v", job)
	}
	if n := tooEarly.Load(); n != 0 {
		t.Fatalf("%d job record writes before the credential was stored", n)
	}
	// The owner still sees that the executing call was answered.
	for _, step := range job["steps"].([]any) {
		if step := step.(map[string]any); step["name"] == stepExecute {
			if subs, _ := step["substeps"].([]any); len(subs) != 1 || subs[0].(map[string]any)["status"] != "done" {
				t.Fatalf("execute step = %v", step)
			}
		}
	}
}

func TestExecuteNeedsADurableMarker(t *testing.T) {
	env := newInheritTestEnv(t)
	env.svc.redis.AddHook(failingSetHook{match: func(body string) bool { return strings.Contains(body, `"code_state":"unknown"`) }})
	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	env.confirmJob(id)
	job := env.waitStatus(id, "failed")
	if env.game.called("execute") {
		t.Fatal("the game was asked to execute although the record does not say so")
	}
	if errorCode(job) != codeStoreUnavailable || job["code_state"] != "unused" {
		t.Fatalf("job = %v", job)
	}
}

func TestExecuteFailureKeepsTheCodeUnusedOnlyOnADefiniteAnswer(t *testing.T) {
	status := func(code int) error {
		return harukiSekai.NewAPIError("/inherit/user/x", "POST", code, "non-200 response", nil)
	}
	for _, tc := range []struct {
		name      string
		err       error
		wantCode  string
		wantState inheritCodeState
	}{
		{"never sent", harukiSekai.NewAuthError("inherit", "interrupted", fmt.Errorf("%w: %w", harukiSekai.ErrTransferNotSent, context.Canceled)), codeGameUnavailable, codeStateUnused},
		{"403", status(403), codeInheritInvalid, codeStateRejected},
		{"405", status(405), codeInheritRestricted, codeStateUnused},
		{"captcha", errFakeCaptcha, codeCaptchaRequired, codeStateUnused},
		{"426", status(426), codeGameVersionOutdated, codeStateUnused},
		{"timeout", context.DeadlineExceeded, codeExecuteUncertain, codeStateUnknown},
		{"connection lost", status(0), codeExecuteUncertain, codeStateUnknown},
		{"500", status(500), codeExecuteUncertain, codeStateUnknown},
		{"503", status(503), codeExecuteUncertain, codeStateUnknown},
		{"unexpected status", status(409), codeExecuteUncertain, codeStateUnknown},
		{"unreadable 200", errors.New("msgpack: unexpected EOF"), codeExecuteUncertain, codeStateUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newInheritTestEnv(t)
			env.game.executeErr = tc.err
			id := env.createJob(validJobRequest())
			env.waitStatus(id, "awaiting_confirm")
			env.confirmJob(id)
			job := env.waitStatus(id, "failed")
			if errorCode(job) != tc.wantCode || job["code_state"] != string(tc.wantState) {
				t.Errorf("code = %s, state = %v, want %s, %s", errorCode(job), job["code_state"], tc.wantCode, tc.wantState)
			}
			if tc.wantState != codeStateUnused && strings.Contains(errorMessage(job), codeValidClaim) {
				t.Errorf("message claims the code is still valid: %s", errorMessage(job))
			}
		})
	}
}

// A process that is killed leaves its last saved record behind. What the
// owner reads then must follow from how far the job really got.
func TestJobOfAKilledProcess(t *testing.T) {
	type record func(env *inheritTestEnv, job *inheritJob)
	storeEntry := func(env *inheritTestEnv, job *inheritJob) {
		env.t.Helper()
		key, err := env.svc.vault.CreateKey(env.t.Context(), testOwner, inheritvault.SecretKindPassword, []byte(testOwnerPassword))
		if err != nil {
			env.t.Fatal(err)
		}
		if _, err := env.svc.vault.PutCredential(env.t.Context(), inheritvault.CredentialInput{
			EntryID: inheritvault.NewEntryID(), UserID: testOwner, Server: "en", GameUserID: testGameUID, JobID: job.ID,
			KeyVersion: key.KeyVersion, PublicKey: key.PublicKey, Credential: []byte(testGameCredential),
		}); err != nil {
			env.t.Fatal(err)
		}
	}
	executing := func(job *inheritJob, state inheritCodeState) {
		job.CurrentStep, job.CodeState = stepExecute, state
		job.step(stepExecute).Status = stepRunning
	}
	for _, tc := range []struct {
		name      string
		record    record
		wantCode  string
		wantState string
		valid     bool
		inVault   bool
	}{
		{"before the executing call", func(_ *inheritTestEnv, job *inheritJob) {
			executing(job, codeStateUnused)
		}, codeJobInterrupted, "unused", true, false},
		{"during the executing call", func(_ *inheritTestEnv, job *inheritJob) {
			executing(job, codeStateUnknown)
		}, codeExecuteUncertain, "unknown", false, false},
		{"after the credential was stored but before the record said so", func(env *inheritTestEnv, job *inheritJob) {
			executing(job, codeStateUnknown)
			storeEntry(env, job)
		}, codeJobInterrupted, "used", false, true},
		{"after the transfer, credential not found", func(_ *inheritTestEnv, job *inheritJob) {
			executing(job, codeStateUsed)
		}, codeExecuteUncertain, "used", false, false},
		{"record of the previous version", func(_ *inheritTestEnv, job *inheritJob) {
			executing(job, "")
		}, codeExecuteUncertain, "unknown", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newInheritTestEnv(t)
			job := newInheritJob(testOwner, "en", "suite", "random", time.Now().UTC())
			job.Instance = "a killed process"
			tc.record(env, job)
			if err := env.svc.jobs.save(t.Context(), job); err != nil {
				t.Fatal(err)
			}
			got := env.job(job.ID)
			if got["status"] != "failed" || errorCode(got) != tc.wantCode || got["code_state"] != tc.wantState {
				t.Fatalf("job = %v", got)
			}
			if strings.Contains(errorMessage(got), codeValidClaim) != tc.valid {
				t.Errorf("message = %s", errorMessage(got))
			}
			if (got["vault_entry_id"] != nil) != tc.inVault || slices.Contains(warningCodes(got), codeIssueCodeFailed) != tc.inVault {
				t.Errorf("vault entry = %v, warnings = %v", got["vault_entry_id"], warningCodes(got))
			}
		})
	}
}

// A killed process cannot release its lease. The missing heartbeat frees the
// owner long before the lease would.
func TestMissingHeartbeatEndsAJobBeforeItsLease(t *testing.T) {
	env := newInheritTestEnv(t)
	job := newInheritJob(testOwner, "en", "suite", "random", time.Now().UTC().Add(-time.Minute))
	job.UpdatedAt = time.Now().UTC().Add(-time.Minute)
	job.CodeState = codeStateUnknown
	if err := env.svc.jobs.save(t.Context(), job); err != nil {
		t.Fatal(err)
	}
	env.redis.Set(inheritActiveKeyPrefix+testOwner, job.ID)
	stop := env.svc.startHeartbeat(job.ID)
	if got := env.job(job.ID); got["status"] != "running" {
		t.Fatalf("job with a heartbeat = %v", got)
	}
	if _, p := env.svc.claimActive(t.Context(), testOwner, "next"); p != errJobAlreadyRunning {
		t.Fatalf("claim while the job lives = %v", p)
	}
	stop()
	env.redis.FastForward(env.svc.heartbeatTTL + time.Second)
	if got := env.job(job.ID); errorCode(got) != codeExecuteUncertain {
		t.Fatalf("job without a heartbeat = %v", got)
	}
	if _, p := env.svc.claimActive(t.Context(), testOwner, "next"); p != nil {
		t.Fatalf("claim after the process died = %v", p)
	}
}

func TestPanicInAJobIsReportedAndFreesTheOwner(t *testing.T) {
	env := newInheritTestEnv(t)
	env.game.onExecute = func() { panic("decoder bug") }
	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	env.confirmJob(id)
	job := env.waitStatus(id, "failed")
	if errorCode(job) != codeExecuteUncertain || strings.Contains(errorMessage(job), codeValidClaim) {
		t.Fatalf("job = %v", job)
	}
	waitFor(t, func() bool { return env.svc.registry.get(id) == nil })
	env.game.onExecute = nil
	env.runToSuccess()
}

// Neither store takes the credential and the login fails too: the job holds
// the only way back into the account and keeps trying until a store is back.
func TestCredentialIsRescuedWhenNoCodeCouldBeIssued(t *testing.T) {
	env := newInheritTestEnv(t)
	env.svc.rescuePause = 20 * time.Millisecond
	env.game.loginErr = errors.New("login failed")
	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	rt := env.svc.registry.get(id)
	env.game.onExecute = func() {
		_ = env.vaultClient.Close()
		env.redis.SetError("redis is down")
	}
	env.confirmJob(id)
	waitFor(t, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return slices.ContainsFunc(rt.job.Warnings, func(w jobProblem) bool { return w.Code == codeVaultStoreFailed })
	})
	waitFor(t, func() bool { return env.game.called("login") })
	env.redis.SetError("")
	job := env.waitStatus(id, "failed")
	if errorCode(job) != codeLoginFailed || job["vault_entry_id"] == nil || slices.Contains(warningCodes(job), codeVaultStoreFailed) {
		t.Fatalf("job = %v", job)
	}
	if !env.redis.Exists("inherit:vault:fallback:" + job["vault_entry_id"].(string)) {
		t.Fatal("credential was not stored")
	}
}

// Neither store takes anything after the executing call, but the game issues a
// new code: it exists only in this process. An ordinary restart must not drop
// it while a store may still come back.
func TestRestartWaitsUntilAStoreHasTheOnlyCopyOfTheNewCode(t *testing.T) {
	for name, tc := range map[string]struct {
		vault   func(env *inheritTestEnv) *inheritvault.Store
		inVault bool
	}{
		"in the vault": {func(env *inheritTestEnv) *inheritvault.Store { return env.svc.vault }, true},
		"in the job record": {func(env *inheritTestEnv) *inheritvault.Store {
			return inheritvault.NewStore(env.vaultClient, nil, env.svc.vault.Master())
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			env := newInheritTestEnv(t)
			group := harukiBackground.NewTaskGroup(nil)
			env.svc.runner, env.svc.rescuePause, env.svc.vault = group, 20*time.Millisecond, tc.vault(env)
			env.game.onExecute = func() {
				_ = env.vaultClient.Close()
				env.redis.SetError("redis is down")
			}
			id := env.createJob(validJobRequest())
			if job := env.confirmAndWait(id, "succeeded", "failed"); job["status"] != "succeeded" || job["new_code"] == nil || job["vault_entry_id"] != nil {
				t.Fatalf("job = %v", job)
			}

			drained := make(chan error, 1)
			group.BeginShutdown()
			go func() { drained <- group.Drain(30*time.Second, time.Now().Add(time.Minute)) }()
			select {
			case err := <-drained:
				t.Fatalf("the drain ended (%v) with the only copy of the new code in memory", err)
			case <-time.After(100 * time.Millisecond):
			}
			env.redis.SetError("")
			if err := <-drained; err != nil {
				t.Fatalf("drain = %v", err)
			}

			// The next process only has what is in the stores.
			waitFor(t, func() bool { return env.svc.registry.get(id) == nil })
			job := env.job(id)
			if job["status"] != "succeeded" || job["current_step"] != stepDone || job["new_code"] == nil || (job["vault_entry_id"] != nil) != tc.inVault {
				t.Fatalf("job after the restart = %v", job)
			}
			if slices.Contains(warningCodes(job), codeVaultStoreFailed) == tc.inVault {
				t.Errorf("warnings = %v", warningCodes(job))
			}
		})
	}
}

func TestLostCredentialIsNotReportedAsSaved(t *testing.T) {
	env := newInheritTestEnv(t)
	env.svc.rescuePause, env.svc.rescueWindow = time.Millisecond, 0
	env.game.loginErr = errors.New("login failed")
	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	env.game.onExecute = func() {
		_ = env.vaultClient.Close()
		env.redis.SetError("redis is down")
	}
	rt := env.svc.registry.get(id)
	env.confirmJob(id)
	waitFor(t, func() bool {
		rt.mu.Lock()
		defer rt.mu.Unlock()
		return rt.job.Status.terminal()
	})
	if got := rt.job.Error; got.Code != codeCredentialLost || strings.Contains(got.Message, "已保存") {
		t.Fatalf("error = %+v", got)
	}
}

// The default drain must cover the longest way from the executing call to a
// stored code: one phase plus the vault's retries with PostgreSQL down.
func TestDefaultTransferDrainCoversTheTransferPhase(t *testing.T) {
	if drain := config.DefaultTransferDrainTimeoutSeconds * time.Second; drain < inheritPhaseTimeout+45*time.Second {
		t.Fatalf("default drain %s is too short for a phase of %s", drain, inheritPhaseTimeout)
	}
}

// A WebSocket runs on goroutines no middleware covers. A panic in either of
// them ends the socket, not the process, and leaves no slot or lock behind.
func TestPanicInAJobSocketEndsOnlyTheSocket(t *testing.T) {
	for name, trigger := range map[string]func(t *testing.T, conn *websocket.Conn){
		"writer": func(*testing.T, *websocket.Conn) {},
		"command reader": func(t *testing.T, conn *websocket.Conn) {
			if snapshot := readWS(t, conn); snapshot.Type != "snapshot" {
				t.Fatalf("first frame = %q, want snapshot", snapshot.Type)
			}
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"cancel"}`)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newInheritTestEnv(t)
			env.svc.confirmTimeout = time.Minute
			// The upgrade checks the session once, the snapshot a second time and
			// a command a third time.
			panicAt := int32(2)
			if name == "command reader" {
				panicAt = 3
			}
			var checks atomic.Int32
			env.svc.wsSessionActive = func(context.Context, string, string, string) bool {
				if checks.Add(1) == panicAt {
					panic("session check bug")
				}
				return true
			}
			base := wsTestServer(t, env)
			id := env.createJob(validJobRequest())
			env.waitStatus(id, "awaiting_confirm")
			conn := dialJobWS(t, env, base, id, "")
			trigger(t, conn)
			for {
				if _, _, err := conn.ReadMessage(); err != nil {
					if e, ok := err.(net.Error); ok && e.Timeout() {
						t.Fatal("the socket stayed open")
					}
					break
				}
			}
			waitFor(t, func() bool {
				env.svc.wsSlots.mu.Lock()
				defer env.svc.wsSlots.mu.Unlock()
				return env.svc.wsSlots.active == 0
			})
			env.confirmJob(id)
			env.waitStatus(id, "succeeded")
		})
	}
}
