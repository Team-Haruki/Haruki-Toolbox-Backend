package upload

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiSekai "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"
	"github.com/fasthttp/websocket"
)

var errFakeCaptcha = fmt.Errorf("%w: %w", harukiSekai.ErrCaptchaRequired,
	harukiSekai.NewAPIError("/inherit/user/<redacted>", "POST", http.StatusMethodNotAllowed, "captcha required", nil))

// jpJobRequest is a job for the server whose inherit calls need a WAF token.
func jpJobRequest() map[string]any {
	req := validJobRequest()
	req["server"] = "jp"
	return req
}

// withCaptchaService points the env at a captcha service, so gated jobs wait
// for a token instead of going on without one.
func (env *inheritTestEnv) withCaptchaService(url string) {
	env.svc.deps.InheritCaptchaServiceURL = url
}

func (env *inheritTestEnv) solveCaptcha(server harukiUtils.SupportedInheritUploadServer, token string) {
	env.t.Helper()
	if err := env.svc.storeWAFToken(context.Background(), server, token, 0); err != nil {
		env.t.Fatal(err)
	}
}

func TestGameFailureCodeClassifiesCaptcha(t *testing.T) {
	// A WAF 405 captcha challenge, as the session reports it.
	if got := gameFailureCode(errFakeCaptcha); got != codeCaptchaRequired {
		t.Fatalf("captcha 405 classified as %q, want %q", got, codeCaptchaRequired)
	}
	// A plain 405 without the WAF action header is a real inherit restriction.
	restricted := harukiSekai.NewAPIError("/inherit/user/x", "POST", http.StatusMethodNotAllowed, "non-200 response", nil)
	if got := gameFailureCode(restricted); got != codeInheritRestricted {
		t.Fatalf("plain 405 classified as %q, want %q", got, codeInheritRestricted)
	}
	if jobMessages[codeCaptchaRequired] == "" {
		t.Fatal("codeCaptchaRequired has no user-facing message")
	}
}

func TestWAFTokenStore(t *testing.T) {
	env := newInheritTestEnv(t)
	ctx := context.Background()
	if got := env.svc.wafToken(ctx, "jp"); got != "" {
		t.Fatalf("empty store = %q, want empty", got)
	}
	if err := env.svc.storeWAFToken(ctx, "jp", "token-xyz", 30*time.Second); err != nil {
		t.Fatalf("storeWAFToken: %v", err)
	}
	if tok, ttl := env.svc.wafTokenTTL(ctx, "jp"); tok != "token-xyz" || ttl != 30*time.Second {
		t.Fatalf("stored = %q for %s", tok, ttl)
	}
	// Per-server isolation.
	if got := env.svc.wafToken(ctx, "en"); got != "" {
		t.Fatalf("en token leaked = %q, want empty", got)
	}
	// A TTL the service did not give, or an absurd one, falls back to the default.
	for _, ttl := range []time.Duration{0, -time.Second, time.Hour} {
		_ = env.svc.storeWAFToken(ctx, "jp", "token-xyz", ttl)
		if _, got := env.svc.wafTokenTTL(ctx, "jp"); got != inheritWAFTokenTTL {
			t.Fatalf("ttl %s stored as %s", ttl, got)
		}
	}
	// Dropping another token keeps the cached one; dropping the cached one removes it.
	env.svc.dropWAFToken("jp", "older-token")
	if env.svc.wafToken(ctx, "jp") != "token-xyz" {
		t.Fatal("a newer token was dropped")
	}
	env.svc.dropWAFToken("jp", "token-xyz")
	if env.svc.wafToken(ctx, "jp") != "" {
		t.Fatal("the refused token is still cached")
	}
}

func TestOnlyGatedServersWaitForCaptcha(t *testing.T) {
	if !harukiSekai.InheritCaptchaGated("jp") || harukiSekai.InheritCaptchaGated("en") {
		t.Fatal("JP is gated by the WAF CAPTCHA, EN is not")
	}
	env := newInheritTestEnv(t)
	env.withCaptchaService("ws://captcha.test")
	// EN has no captcha: the job reaches the confirmation with no token at all.
	id := env.createJob(validJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	if tok := env.game.waf(); tok != "" {
		t.Fatalf("EN job was given a WAF token %q", tok)
	}
}

func TestGatedJobWithoutCaptchaServiceDoesNotWait(t *testing.T) {
	env := newInheritTestEnv(t)
	env.game.previewErr = errFakeCaptcha
	id := env.createJob(jpJobRequest())
	job := env.waitStatus(id, "failed")
	if code := job["error"].(map[string]any)["code"]; code != codeCaptchaRequired {
		t.Fatalf("error = %v", job["error"])
	}
}

func TestJobWaitsForCaptchaThenResumes(t *testing.T) {
	env := newInheritTestEnv(t)
	env.withCaptchaService("ws://captcha.test")
	// No cached WAF token: the job pauses before the gated preview call, and
	// holds no concurrency slot while a human solves the challenge.
	id := env.createJob(jpJobRequest())
	env.waitStatus(id, "awaiting_captcha")
	if !env.game.called("bootstrap") || env.game.called("preview") {
		t.Fatal("the job must bootstrap, then wait before the preview")
	}
	if held := len(env.svc.limiter.slots("jp")); held != 0 {
		t.Fatalf("a waiting job holds %d slots", held)
	}
	env.solveCaptcha("jp", "solved-token")
	env.waitStatus(id, "awaiting_confirm")
	if tok := env.game.waf(); tok != "solved-token" {
		t.Fatalf("game WAF token = %q, want solved-token", tok)
	}

	// The token is gone by the time the owner confirms: the job waits again
	// right before the executing call, and goes on with the new token.
	env.redis.Del(inheritWAFTokenKey("jp"))
	if res := env.call(testOwner, "POST", "/api/inherit/jobs/"+id+"/confirm", ownerPW()); res.Status != http.StatusAccepted {
		t.Fatalf("confirm = %d %s", res.Status, res.Raw)
	}
	env.waitStatus(id, "awaiting_captcha")
	if env.game.called("execute") {
		t.Fatal("executed without a token")
	}
	env.solveCaptcha("jp", "second-token")
	env.waitStatus(id, "succeeded")
	if tok := env.game.waf(); tok != "second-token" {
		t.Fatalf("game WAF token = %q, want second-token", tok)
	}
}

func TestCancelWhileWaitingForCaptchaAfterConfirm(t *testing.T) {
	env := newInheritTestEnv(t)
	env.withCaptchaService("ws://captcha.test")
	env.solveCaptcha("jp", "first-token")
	id := env.createJob(jpJobRequest())
	env.waitStatus(id, "awaiting_confirm")
	env.redis.Del(inheritWAFTokenKey("jp"))
	if res := env.call(testOwner, "POST", "/api/inherit/jobs/"+id+"/confirm", ownerPW()); res.Status != http.StatusAccepted {
		t.Fatalf("confirm = %d %s", res.Status, res.Raw)
	}
	env.waitStatus(id, "awaiting_captcha")
	// Confirmed, but the executing call has not been sent: still cancellable.
	if res := env.call(testOwner, "POST", "/api/inherit/jobs/"+id+"/cancel", nil); res.Status != http.StatusOK {
		t.Fatalf("cancel = %d %s", res.Status, res.Raw)
	}
	env.waitStatus(id, "cancelled")
	// A token that arrives now must not revive it.
	env.solveCaptcha("jp", "late-token")
	time.Sleep(50 * time.Millisecond)
	if env.game.called("execute") {
		t.Fatal("a cancelled job executed the inherit")
	}
}

func TestRefusedTokenIsDroppedFromTheCache(t *testing.T) {
	env := newInheritTestEnv(t)
	env.withCaptchaService("ws://captcha.test")
	env.solveCaptcha("jp", "stale-token")
	env.game.previewErr = errFakeCaptcha
	id := env.createJob(jpJobRequest())
	job := env.waitStatus(id, "failed")
	if code := job["error"].(map[string]any)["code"]; code != codeCaptchaRequired {
		t.Fatalf("error = %v", job["error"])
	}
	if tok := env.svc.wafToken(context.Background(), "jp"); tok != "" {
		t.Fatalf("the refused token %q is still cached", tok)
	}
}

func TestCaptchaTokenFrom(t *testing.T) {
	tok, ttl, ok := captchaTokenFrom([]byte(`{"type":"token","data":"abc","ttl_seconds":45}`))
	if !ok || tok != "abc" || ttl != 45*time.Second {
		t.Fatalf("token message = %q %s %v", tok, ttl, ok)
	}
	for _, msg := range []string{
		`{"type":"frame","data":"abc"}`, `{"type":"solved","status":"ok"}`, `not json`, `[]`,
		`{"type":"token","data":"` + strings.Repeat("x", captchaControlMaxLen) + `"}`,
	} {
		if _, _, ok := captchaTokenFrom([]byte(msg)); ok {
			t.Fatalf("%.40s read as a token", msg)
		}
	}
}

// fakeCaptchaService is the inherit-captcha service as the backend sees it:
// one frame, then, after the first click, the token and "solved".
type fakeCaptchaService struct {
	mu     sync.Mutex
	clicks []string
	dials  int
}

func (f *fakeCaptchaService) start(t *testing.T) string {
	return startCaptchaSocket(t, nil, func(conn *websocket.Conn) {
		f.mu.Lock()
		f.dials++
		f.mu.Unlock()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"frame","data":"anBlZw=="}`))
		_, click, err := conn.ReadMessage()
		if err != nil {
			return
		}
		f.mu.Lock()
		f.clicks = append(f.clicks, string(click))
		f.mu.Unlock()
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"token","data":"service-token","ttl_seconds":40}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"solved","status":"ok"}`))
		_, _, _ = conn.ReadMessage()
	})
}

func startCaptchaSocket(t *testing.T, subprotocols []string, handle func(*websocket.Conn)) string {
	t.Helper()
	upgrader := websocket.Upgrader{Subprotocols: subprotocols}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ws" {
			http.NotFound(w, r)
			return
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		handle(conn)
	}))
	t.Cleanup(srv.Close)
	return "ws" + strings.TrimPrefix(srv.URL, "http")
}

func TestCaptchaWebSocketAcknowledgesRetriesWithoutExtendingExpiry(t *testing.T) {
	env := newInheritTestEnv(t)
	env.withCaptchaService(startCaptchaSocket(t, []string{captchaAckProtocol}, func(conn *websocket.Conn) {
		if conn.Subprotocol() != captchaAckProtocol {
			t.Error("did not negotiate captcha acknowledgements")
			return
		}
		_, click, err := conn.ReadMessage()
		if err != nil || string(click) != `{"type":"click","x":120,"y":340}` {
			t.Errorf("expected only the click to be forwarded, got %s (%v)", click, err)
			return
		}
		for _, remaining := range []time.Duration{40 * time.Second, 35 * time.Second} {
			if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"token","data":"service-token","ttl_seconds":40}`)); err != nil {
				t.Error(err)
				return
			}
			_, ack, err := conn.ReadMessage()
			if err != nil || string(ack) != `{"type":"token_ack"}` {
				t.Errorf("acknowledgement = %s (%v)", ack, err)
				return
			}
			if tok, ttl := env.svc.wafTokenTTL(context.Background(), "jp"); tok != "service-token" || ttl != remaining {
				t.Errorf("result was not stored before the acknowledgement, or its TTL changed: remaining %s, want %s", ttl, remaining)
			}
			env.redis.FastForward(5 * time.Second)
		}
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"solved","status":"ok"}`))
	}))
	base := wsTestServer(t, env)
	id := env.createJob(jpJobRequest())
	env.waitStatus(id, "awaiting_captcha")
	conn, _, err := dialCaptchaWS(t, base, testOwner)
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range []string{`{"type":"token_ack"}`, `{"type":"click","x":120,"y":340}`} {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
			t.Fatal(err)
		}
	}
	if got := readCaptchaWS(t, conn); got != `{"type":"solved","status":"ok"}` {
		t.Fatalf("browser received %s", got)
	}
	env.waitStatus(id, "awaiting_confirm")
}

func TestCaptchaWebSocketReportsMissingResultAndKeepsJob(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  string
		want string
	}{
		{name: "connection closed"},
		{name: "solved without token", msg: `{"type":"solved","status":"ok"}`},
		{name: "oversized result", msg: `{"type":"token","data":"` + strings.Repeat("x", captchaControlMaxLen) + `"}`},
		{name: "malformed message", msg: `{"type":`},
		{name: "another user is verifying", msg: `{"type":"busy","status":"another solve is in progress"}`, want: `{"type":"busy","status":"another solve is in progress"}`},
		{name: "challenge could not load", msg: `{"type":"error","status":"challenge_load_failed"}`, want: `{"type":"error","status":"challenge_load_failed"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newInheritTestEnv(t)
			env.withCaptchaService(startCaptchaSocket(t, nil, func(conn *websocket.Conn) {
				if tc.msg != "" {
					_ = conn.WriteMessage(websocket.TextMessage, []byte(tc.msg))
				}
			}))
			base := wsTestServer(t, env)
			id := env.createJob(jpJobRequest())
			env.waitStatus(id, "awaiting_captcha")
			conn, _, err := dialCaptchaWS(t, base, testOwner)
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			if want == "" {
				want = `{"type":"error","status":"verification_lost"}`
			}
			if got := readCaptchaWS(t, conn); got != want {
				t.Fatalf("did not present the expected outcome to the browser, got %d bytes", len(got))
			}
			if env.svc.wafToken(context.Background(), "jp") != "" {
				t.Fatal("stored a result from a failed verification")
			}
			env.waitStatus(id, "awaiting_captcha")
		})
	}
}

func TestCaptchaWebSocketDoesNotAcknowledgeAnUnstoredResult(t *testing.T) {
	env := newInheritTestEnv(t)
	serviceDone := make(chan struct{})
	env.withCaptchaService(startCaptchaSocket(t, []string{captchaAckProtocol}, func(conn *websocket.Conn) {
		defer close(serviceDone)
		env.redis.SetError("ERR test result store unavailable")
		defer env.redis.SetError("")
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"token","data":"service-token","ttl_seconds":40}`))
		if _, _, err := conn.ReadMessage(); err == nil {
			t.Error("received an acknowledgement after a cache failure")
		}
	}))
	base := wsTestServer(t, env)
	id := env.createJob(jpJobRequest())
	env.waitStatus(id, "awaiting_captcha")
	conn, _, err := dialCaptchaWS(t, base, testOwner)
	if err != nil {
		t.Fatal(err)
	}
	if got := readCaptchaWS(t, conn); got != `{"type":"error","status":"verification_lost"}` {
		t.Fatalf("store failure message = %s", got)
	}
	<-serviceDone
	env.waitStatus(id, "awaiting_captcha")
}

func TestCaptchaWebSocketKeepsAStoredResultWhenTheServiceCannotConfirm(t *testing.T) {
	env := newInheritTestEnv(t)
	env.withCaptchaService(startCaptchaSocket(t, nil, func(conn *websocket.Conn) {
		_ = conn.WriteMessage(websocket.BinaryMessage, []byte("ignored non-JSON frame"))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"token","data":"service-token","ttl_seconds":40}`))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"error","status":"verification_lost"}`))
	}))
	base := wsTestServer(t, env)
	id := env.createJob(jpJobRequest())
	env.waitStatus(id, "awaiting_captcha")
	conn, _, err := dialCaptchaWS(t, base, testOwner)
	if err != nil {
		t.Fatal(err)
	}
	if got := readCaptchaWS(t, conn); got != `{"type":"solved","status":"ok"}` {
		t.Fatalf("stored result message = %s", got)
	}
	env.waitStatus(id, "awaiting_confirm")
}

func dialCaptchaWS(t *testing.T, base, user string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	conn, res, err := websocket.DefaultDialer.Dial(base+"/api/inherit/captcha/ws", http.Header{"X-Test-User": {user}})
	if err == nil {
		t.Cleanup(func() { _ = conn.Close() })
		_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	}
	return conn, res, err
}

func readCaptchaWS(t *testing.T, conn *websocket.Conn) string {
	t.Helper()
	_, body, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return string(body)
}

func TestCaptchaWebSocketRelaysTheSolveAndKeepsTheToken(t *testing.T) {
	env := newInheritTestEnv(t)
	service := &fakeCaptchaService{}
	env.withCaptchaService(service.start(t))
	base := wsTestServer(t, env)

	// No job waits for a captcha: nothing to solve, the service is not dialled.
	if _, res, err := dialCaptchaWS(t, base, testOwner); err == nil || res == nil || res.StatusCode != http.StatusConflict {
		t.Fatalf("socket without a waiting job: err=%v res=%v", err, res)
	}
	if res := env.call(testOwner, "GET", "/api/inherit/captcha/ws", nil); res.Status != http.StatusUpgradeRequired {
		t.Fatalf("plain GET = %d %s", res.Status, res.Raw)
	}
	if res := env.call("", "GET", "/api/inherit/captcha/ws", nil); res.Status != http.StatusUnauthorized {
		t.Fatalf("no session = %d %s", res.Status, res.Raw)
	}

	id := env.createJob(jpJobRequest())
	env.waitStatus(id, "awaiting_captcha")
	// Somebody else's job does not open the socket.
	if _, res, err := dialCaptchaWS(t, base, testIntruder); err == nil || res == nil || res.StatusCode != http.StatusConflict {
		t.Fatalf("intruder socket: err=%v res=%v", err, res)
	}

	conn, _, err := dialCaptchaWS(t, base, testOwner)
	if err != nil {
		t.Fatal(err)
	}
	// One socket per user.
	if _, res, err := dialCaptchaWS(t, base, testOwner); err == nil || res == nil || res.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second socket: err=%v res=%v", err, res)
	}
	if got := readCaptchaWS(t, conn); got != `{"type":"frame","data":"anBlZw=="}` {
		t.Fatalf("first message = %s", got)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"click","x":120,"y":340}`)); err != nil {
		t.Fatal(err)
	}
	// The token message stops at the backend; the browser only hears "solved".
	if got := readCaptchaWS(t, conn); got != `{"type":"solved","status":"ok"}` {
		t.Fatalf("after the click = %s", got)
	}
	if tok, ttl := env.svc.wafTokenTTL(context.Background(), "jp"); tok != "service-token" || ttl != 40*time.Second {
		t.Fatalf("cached = %q for %s", tok, ttl)
	}
	service.mu.Lock()
	clicks := append([]string(nil), service.clicks...)
	service.mu.Unlock()
	if len(clicks) != 1 || clicks[0] != `{"type":"click","x":120,"y":340}` {
		t.Fatalf("service saw clicks %v", clicks)
	}
	env.waitStatus(id, "awaiting_confirm")
	if tok := env.game.waf(); tok != "service-token" {
		t.Fatalf("game WAF token = %q", tok)
	}
}

func TestCaptchaWebSocketWhenTheServiceIsDown(t *testing.T) {
	env := newInheritTestEnv(t)
	env.withCaptchaService("ws://127.0.0.1:1")
	base := wsTestServer(t, env)
	id := env.createJob(jpJobRequest())
	env.waitStatus(id, "awaiting_captcha")
	conn, _, err := dialCaptchaWS(t, base, testOwner)
	if err != nil {
		t.Fatal(err)
	}
	if got := readCaptchaWS(t, conn); got != `{"type":"error","status":"captcha_service_unreachable"}` {
		t.Fatalf("message = %s", got)
	}
}

func TestCaptchaWebSocketEndsWithTheSession(t *testing.T) {
	env := newInheritTestEnv(t)
	var revoked atomic.Bool
	env.svc.wsSessionActive = func(_ context.Context, userID, _, _ string) bool {
		return userID == testOwner && !revoked.Load()
	}
	env.svc.captchaPingEvery = 10 * time.Millisecond
	serviceDone := make(chan struct{})
	env.withCaptchaService(startCaptchaSocket(t, nil, func(conn *websocket.Conn) {
		defer close(serviceDone)
		_ = conn.SetReadDeadline(time.Now().Add(time.Minute))
		_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"frame","data":"anBlZw=="}`))
		_, _, _ = conn.ReadMessage()
	}))
	base := wsTestServer(t, env)
	id := env.createJob(jpJobRequest())
	env.waitStatus(id, "awaiting_captcha")
	conn, _, err := dialCaptchaWS(t, base, testOwner)
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(time.Minute))
	if got := readCaptchaWS(t, conn); got != `{"type":"frame","data":"anBlZw=="}` {
		t.Fatalf("first message = %s", got)
	}
	revoked.Store(true)
	_, body, err := conn.ReadMessage()
	var timeout net.Error
	if err == nil || errors.As(err, &timeout) && timeout.Timeout() {
		t.Fatalf("the socket outlived its session: %s, %v", body, err)
	}
	// The solve ends too, and the user can open the next one.
	<-serviceDone
	env.waitStatus(id, "awaiting_captcha")
}
