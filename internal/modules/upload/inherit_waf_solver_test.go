package upload

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	json "encoding/json/v2"
)

func withTestWAFSolver(env *inheritTestEnv, url string) {
	env.withCaptchaService("ws://captcha.test")
	env.svc.deps.InheritWAFSolverURL = url
	env.svc.deps.InheritWAFSolverKey = "test-solver-key-at-least-16"
	env.svc.deps.SekaiClient.JPServerAPIHost = "production-game-api.sekai.colorfulpalette.org"
}

func captchaStepStatus(t *testing.T, job map[string]any, name string) (string, []any) {
	t.Helper()
	for _, raw := range job["steps"].([]any) {
		step := raw.(map[string]any)
		if step["name"] == name {
			substeps, _ := step["substeps"].([]any)
			return step["status"].(string), substeps
		}
	}
	t.Fatalf("missing step %s", name)
	return "", nil
}

func TestWAFAutoSolveUsesTokenBeforePreview(t *testing.T) {
	env := newInheritTestEnv(t)
	var calls atomic.Int32
	solver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/solve" || r.Method != http.MethodPost {
			t.Errorf("solver request = %s %s", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"errorId":0,"status":"ready","solution":{"token":"auto-token"}}`))
	}))
	defer solver.Close()
	withTestWAFSolver(env, solver.URL)

	id := env.createJob(jpJobRequest())
	job := env.waitStatus(id, "awaiting_confirm")
	if got := calls.Load(); got != 1 {
		t.Fatalf("solver calls = %d, want 1", got)
	}
	if got := env.game.waf(); got != "auto-token" {
		t.Fatalf("game WAF token = %q", got)
	}
	if status, substeps := captchaStepStatus(t, job, stepPreviewCaptcha); status != "done" || len(substeps) != 1 {
		t.Fatalf("preview captcha = %s, substeps=%v", status, substeps)
	}
}

func TestWAFAutoSolveFallsBackAfterThreeFailures(t *testing.T) {
	env := newInheritTestEnv(t)
	var calls atomic.Int32
	solver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		http.Error(w, `{"errorId":1,"errorCode":"ERROR_CAPTCHA_UNSOLVABLE"}`, http.StatusBadRequest)
	}))
	defer solver.Close()
	withTestWAFSolver(env, solver.URL)

	id := env.createJob(jpJobRequest())
	job := env.waitStatus(id, "awaiting_captcha")
	if got := calls.Load(); got != inheritWAFSolveAttempts {
		t.Fatalf("solver calls = %d, want %d", got, inheritWAFSolveAttempts)
	}
	if env.game.called("preview") {
		t.Fatal("preview ran without a WAF token")
	}
	if status, substeps := captchaStepStatus(t, job, stepPreviewCaptcha); status != "running" || len(substeps) != 3 {
		t.Fatalf("preview captcha = %s, substeps=%v", status, substeps)
	}
	env.solveCaptcha("jp", "manual-token")
	job = env.waitStatus(id, "awaiting_confirm")
	if status, _ := captchaStepStatus(t, job, stepPreviewCaptcha); status != "done" {
		t.Fatalf("manual captcha step = %s", status)
	}
	if got := env.game.waf(); got != "manual-token" {
		t.Fatalf("game WAF token = %q", got)
	}
}

func TestWAFAutoSolveFallsBackAfterRejectedTokens(t *testing.T) {
	env := newInheritTestEnv(t)
	env.game.probeRejects = inheritWAFSolveAttempts
	var calls atomic.Int32
	solver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"errorId":0,"status":"ready","solution":{"token":"unusable-token"}}`))
	}))
	defer solver.Close()
	withTestWAFSolver(env, solver.URL)
	id := env.createJob(jpJobRequest())
	env.waitStatus(id, "awaiting_captcha")
	if calls.Load() != inheritWAFSolveAttempts {
		t.Fatalf("solver calls = %d", calls.Load())
	}
	if env.game.called("preview") {
		t.Fatal("preview ran with a rejected token")
	}
}

func TestWAFAutoSolveBeforeExecuteAfterConfirmation(t *testing.T) {
	env := newInheritTestEnv(t)
	env.solveCaptcha("jp", "preview-token")
	solver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"errorId":0,"status":"ready","solution":{"token":"execute-token"}}`))
	}))
	defer solver.Close()
	withTestWAFSolver(env, solver.URL)
	id := env.createJob(jpJobRequest())
	previewJob := env.waitStatus(id, "awaiting_confirm")
	if status, _ := captchaStepStatus(t, previewJob, stepPreviewCaptcha); status != "skipped" {
		t.Fatalf("cached preview captcha step = %s", status)
	}
	env.redis.Del(inheritWAFTokenKey("jp"))
	if res := env.call(testOwner, "POST", "/api/inherit/jobs/"+id+"/confirm", ownerPW()); res.Status != http.StatusAccepted {
		t.Fatalf("confirm = %d %s", res.Status, res.Raw)
	}
	job := env.waitStatus(id, "succeeded")
	if status, substeps := captchaStepStatus(t, job, stepExecuteCaptcha); status != "done" || len(substeps) != 1 {
		t.Fatalf("execute captcha = %s, substeps=%v", status, substeps)
	}
	if got := env.game.waf(); got != "execute-token" {
		t.Fatalf("execute token = %q", got)
	}
}

func TestCancelAfterConfirmDuringWAFAutoSolve(t *testing.T) {
	env := newInheritTestEnv(t)
	env.solveCaptcha("jp", "preview-token")
	release := make(chan struct{})
	solver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer solver.Close()
	defer close(release)
	withTestWAFSolver(env, solver.URL)
	id := env.createJob(jpJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	env.redis.Del(inheritWAFTokenKey("jp"))
	if res := env.call(testOwner, "POST", "/api/inherit/jobs/"+id+"/confirm", ownerPW()); res.Status != http.StatusAccepted {
		t.Fatalf("confirm = %d %s", res.Status, res.Raw)
	}
	env.waitStatus(id, "solving_captcha")
	if res := env.call(testOwner, "POST", "/api/inherit/jobs/"+id+"/cancel", nil); res.Status != http.StatusOK {
		t.Fatalf("cancel = %d %s", res.Status, res.Raw)
	}
	env.waitStatus(id, "cancelled")
	if env.game.called("execute") {
		t.Fatal("execute ran after cancellation")
	}
}

func TestWAFAttemptPublishesWebSocketStep(t *testing.T) {
	env := newInheritTestEnv(t)
	rt := &jobRuntime{job: newInheritJob(testOwner, "jp", "suite", "reuse", time.Now())}
	ch, closeSub := rt.subscribe()
	defer closeSub()
	env.svc.reportWAFSolveAttempt(rt, stepPreviewCaptcha, 1, "running")
	select {
	case raw := <-ch:
		var msg wsMessage
		if err := json.Unmarshal(raw, &msg); err != nil {
			t.Fatal(err)
		}
		if msg.Type != "event" || msg.Event == nil || msg.Event.Step != stepPreviewCaptcha || msg.Event.Substep != "auto_1" || msg.Event.Status != "running" {
			t.Fatalf("WS event = %+v", msg.Event)
		}
	case <-time.After(time.Second):
		t.Fatal("missing WS event")
	}
}
