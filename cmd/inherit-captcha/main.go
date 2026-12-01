// inherit-captcha drives a headless Chromium on the inherit egress so a human
// can solve the game's AWS WAF CAPTCHA on the game's own domain. It streams
// the challenge over a WebSocket (CDP screencast), replays the clicks it gets
// back, and reports the solved aws-waf-token to its caller, the toolbox
// backend, which caches it for every inherit call made from this egress.
//
// It holds no game secrets and no toolbox credentials.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/storage"
	"github.com/chromedp/chromedp"
	"github.com/gorilla/websocket"
)

type config struct {
	gameHost      string
	signatureURL  string
	challengePath string
	challengeLang string
	solveLocale   string
	appVersion    string
	userAgent     string
	cdpURL        string
	server        string
	listen        string
	allowFrom     []netip.Prefix
	tokenTTL      time.Duration
	idleTimeout   time.Duration
	solveTimeout  time.Duration
	shotsDir      string
	shotsKeep     time.Duration
	width         int
	maxHeight     int
}

func env(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func envDuration(key string, fallback time.Duration) time.Duration {
	if v := os.Getenv(key); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return fallback
}

func envInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

// parseAllowFrom reads a comma-separated list of addresses and CIDR prefixes.
func parseAllowFrom(raw string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if prefix, err := netip.ParsePrefix(part); err == nil {
			out = append(out, prefix.Masked())
			continue
		}
		addr, err := netip.ParseAddr(part)
		if err != nil {
			return nil, fmt.Errorf("ALLOW_FROM: %q is neither an address nor a prefix", part)
		}
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out, nil
}

func loadConfig() (config, error) {
	allow, err := parseAllowFrom(os.Getenv("ALLOW_FROM"))
	if err != nil {
		return config{}, err
	}
	return config{
		gameHost:      env("GAME_HOST", "production-game-api.sekai.colorfulpalette.org"),
		signatureURL:  env("SIGNATURE_URL", "https://issue.sekai.colorfulpalette.org/api/signature"),
		challengePath: env("CHALLENGE_PATH", "/5976531ca8df6f0921400589abb9abce"),
		challengeLang: env("CHALLENGE_LANG", "ja-JP"),
		solveLocale:   env("SOLVE_LOCALE", "zh-CN"),
		appVersion:    env("APP_VERSION", "7.1.1"),
		userAgent:     env("UA", "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/130.0.0.0 Mobile Safari/537.36"),
		cdpURL:        env("CDP_URL", "http://127.0.0.1:9222/json/version"),
		server:        env("SERVER", "jp"),
		listen:        env("LISTEN", ":8900"),
		allowFrom:     allow,
		tokenTTL:      envDuration("TOKEN_TTL", 45*time.Second),
		idleTimeout:   envDuration("IDLE_TIMEOUT", 90*time.Second),
		solveTimeout:  envDuration("SOLVE_TIMEOUT", 4*time.Minute),
		shotsDir:      os.Getenv("SHOTS_DIR"),
		shotsKeep:     envDuration("SHOTS_KEEP", 7*24*time.Hour),
		width:         envInt("VIEWPORT_WIDTH", 400),
		maxHeight:     envInt("VIEWPORT_MAX_HEIGHT", 760),
	}, nil
}

// allowed reports whether a peer may open a solve session. An empty list
// allows everyone, for a listener that is already private.
func (c config) allowed(remoteAddr string) bool {
	if len(c.allowFrom) == 0 {
		return true
	}
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, prefix := range c.allowFrom {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// message is one WebSocket message, in either direction.
//
// Service to caller: "frame" (data = base64 JPEG, width/height its size),
// "token" (data = the solved token, ttl_seconds; for the backend only),
// "solved", "busy", "error" (status = reason).
// Caller to service: "click" (x, y in frame pixels), and "token_ack" after
// caching the result when the captcha acknowledgement subprotocol is in use.
type message struct {
	Type       string  `json:"type"`
	Data       string  `json:"data,omitempty"`
	X          float64 `json:"x,omitempty"`
	Y          float64 `json:"y,omitempty"`
	Width      int     `json:"width,omitempty"`
	Height     int     `json:"height,omitempty"`
	Status     string  `json:"status,omitempty"`
	TTLSeconds int     `json:"ttl_seconds,omitempty"`
}

// lastSolve remembers until when the last solved token is good. It is only
// what /status reports: the token itself is the backend's to keep, and the
// service never hands one out a second time (the backend may have dropped it
// because the WAF refused it, which the service cannot know).
type lastSolve struct {
	mu      sync.Mutex
	expires time.Time
}

func (l *lastSolve) set(ttl time.Duration) {
	l.mu.Lock()
	l.expires = time.Now().Add(ttl)
	l.mu.Unlock()
}

// left is how long the last solved token is still good for, 0 when it is not.
func (l *lastSolve) left() time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if left := time.Until(l.expires); left > 0 {
		return left
	}
	return 0
}

type service struct {
	cfg     config
	browser context.Context
	http    *http.Client
	solved  lastSolve
	// solving serialises the one headless page: one solve at a time.
	solving  sync.Mutex
	busy     atomic.Bool
	lastShot atomic.Int64
}

func (s *service) challengeURL() string {
	return "https://" + s.cfg.gameHost + s.cfg.challengePath + "?lang=" + s.cfg.challengeLang
}

// cookiePairs picks the signed CloudFront cookies out of Set-Cookie headers.
// The signature endpoint packs several cookies into one header line.
func cookiePairs(setCookie []string) map[string]string {
	out := map[string]string{}
	for _, raw := range setCookie {
		for _, seg := range strings.FieldsFunc(raw, func(r rune) bool { return r == ';' || r == ',' }) {
			name, value, ok := strings.Cut(strings.TrimSpace(seg), "=")
			if !ok {
				continue
			}
			switch name {
			case "CloudFront-Policy", "CloudFront-Signature", "CloudFront-Key-Pair-Id", "CloudFront-Expires":
				out[name] = value
			}
		}
	}
	return out
}

func cookieHeader(pairs map[string]string) string {
	parts := make([]string, 0, len(pairs))
	for _, name := range []string{"CloudFront-Policy", "CloudFront-Signature", "CloudFront-Key-Pair-Id", "CloudFront-Expires"} {
		if v, ok := pairs[name]; ok {
			parts = append(parts, name+"="+v)
		}
	}
	return strings.Join(parts, "; ")
}

// signedCookies asks the game for the signed CloudFront cookies its API
// domain requires.
func (s *service) signedCookies(ctx context.Context) (map[string]string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.signatureURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("signature endpoint answered %d", resp.StatusCode)
	}
	pairs := cookiePairs(resp.Header["Set-Cookie"])
	if pairs["CloudFront-Policy"] == "" || pairs["CloudFront-Signature"] == "" || pairs["CloudFront-Key-Pair-Id"] == "" {
		return nil, errors.New("signature endpoint sent no signed cookies")
	}
	return pairs, nil
}

// renderJS renders the challenge again in the solver's language (the game's
// page hardcodes Japanese) and reports the widget's height once it is there.
const renderJS = `(function(locale){
  try {
    if (typeof AwsWafCaptcha === "undefined") return "sdk-not-loaded";
    if (window.__harukiCaptcha) {
      var box = document.getElementById("haruki-captcha");
      var h = box ? Math.ceil(box.getBoundingClientRect().height) : 0;
      return h > 120 ? "ready:" + h : "rendering";
    }
    var m = document.documentElement.outerHTML.match(/apiKey:\s*"([^"]+)"/);
    if (!m) return "no-apikey";
    document.documentElement.style.background = "#fff";
    document.body.style.margin = "0";
    document.body.innerHTML = '<div id="haruki-captcha" style="padding:8px"></div>';
    window.__harukiCaptcha = true;
    AwsWafCaptcha.renderCaptcha(document.getElementById("haruki-captcha"), {
      apiKey: m[1], defaultLocale: locale, dynamicWidth: true, disableLanguageSelector: true,
      onSuccess: function () { document.title = "SOLVED"; },
      onError: function () { document.title = "ERROR"; }
    });
    return "rendering";
  } catch (e) { return "err:" + e; }
})(%s)`

func (s *service) setViewport(ctx context.Context, height int) error {
	return chromedp.Run(ctx, emulation.SetDeviceMetricsOverride(int64(s.cfg.width), int64(height), 1, true))
}

// loadChallenge opens a fresh challenge in the headless page and returns the
// viewport height that fits it.
func (s *service) loadChallenge(cookies map[string]string) (int, error) {
	ctx, cancel := context.WithTimeout(s.browser, 40*time.Second)
	defer cancel()
	actions := []chromedp.Action{
		network.Enable(), page.Enable(),
		// Every session starts like a new browser. A token left over from the
		// last solve keeps that solve's time when the page refreshes it: it
		// would pass for a new solve while it has only seconds to live.
		network.ClearBrowserCookies(),
		chromedp.ActionFunc(func(c context.Context) error {
			_ = storage.ClearDataForOrigin("https://"+s.cfg.gameHost, "all").Do(c)
			return nil
		}),
	}
	for name, value := range cookies {
		actions = append(actions, chromedp.ActionFunc(func(c context.Context) error {
			return network.SetCookie(name, value).WithDomain(s.cfg.gameHost).WithPath("/").WithSecure(true).Do(c)
		}))
	}
	actions = append(actions, chromedp.Navigate(s.challengeURL()))
	if err := s.setViewport(ctx, s.cfg.maxHeight); err != nil {
		return 0, err
	}
	if err := chromedp.Run(ctx, actions...); err != nil {
		return 0, fmt.Errorf("navigate: %w", err)
	}
	locale, _ := json.Marshal(s.cfg.solveLocale)
	script := fmt.Sprintf(renderJS, locale)
	state := ""
	for deadline := time.Now().Add(25 * time.Second); time.Now().Before(deadline); {
		if err := chromedp.Run(ctx, chromedp.Evaluate(script, &state)); err != nil {
			return 0, fmt.Errorf("render: %w", err)
		}
		if rest, ok := strings.CutPrefix(state, "ready:"); ok {
			height, _ := strconv.Atoi(rest)
			height = min(max(height+16, 360), s.cfg.maxHeight)
			return height, s.setViewport(ctx, height)
		}
		if state == "no-apikey" || strings.HasPrefix(state, "err:") {
			break
		}
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(400 * time.Millisecond):
		}
	}
	return 0, fmt.Errorf("challenge did not render: %s", state)
}

// wafToken reads the aws-waf-token the page holds, and whether the widget
// reported success.
func (s *service) wafToken() (token string, solved bool) {
	ctx, cancel := context.WithTimeout(s.browser, 6*time.Second)
	defer cancel()
	var cookies []*network.Cookie
	var title, docCookie string
	_ = chromedp.Run(ctx, chromedp.ActionFunc(func(c context.Context) error {
		got, err := network.GetCookies().Do(c)
		cookies = got
		return err
	}))
	_ = chromedp.Run(ctx, chromedp.Evaluate(`document.title`, &title), chromedp.Evaluate(`document.cookie`, &docCookie))
	for _, c := range cookies {
		if c.Name == "aws-waf-token" && c.Value != "" {
			return c.Value, title == "SOLVED"
		}
	}
	for _, part := range strings.Split(docCookie, ";") {
		if name, value, ok := strings.Cut(strings.TrimSpace(part), "="); ok && name == "aws-waf-token" && value != "" {
			return value, title == "SOLVED"
		}
	}
	return "", title == "SOLVED"
}

// probeBody is an opaque 16-byte body for the token probe; the WAF answers
// before the game looks at it.
var probeBody, _ = base64.StdEncoding.DecodeString("/6O9YhTzP+c8ty/uImK+2w==")

// wafVerdict reads the answer to a token probe: accepted when the WAF let the
// call through to the game (which then rejects the made-up code), refused on
// the WAF's own 405 captcha answer, and undecided on anything that says
// nothing about the token.
func wafVerdict(status int, wafAction string) (accepted, decided bool) {
	switch {
	case status == http.StatusMethodNotAllowed && strings.EqualFold(wafAction, "captcha"):
		return false, true
	case status == http.StatusForbidden, status == http.StatusTooManyRequests, status >= 500:
		// CloudFront refusing the cookies, a rate limit, maintenance.
		return false, false
	default:
		return true, true
	}
}

// tokenAccepted asks the WAF whether token opens the inherit endpoint, with a
// made-up transfer code no account has.
func (s *service) tokenAccepted(token, cookie string) (accepted, decided bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	url := "https://" + s.cfg.gameHost + "/api/inherit/user/PROBEONLY00000001?isExecuteInherit=False"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader(string(probeBody)))
	if err != nil {
		return false, false
	}
	req.Header.Set("Cookie", cookie)
	req.Header.Set("x-aws-waf-token", token)
	req.Header.Set("X-App-Version", s.cfg.appVersion)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", s.cfg.userAgent)
	resp, err := s.http.Do(req)
	if err != nil {
		return false, false
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 256))
	return wafVerdict(resp.StatusCode, resp.Header.Get("X-Amzn-Waf-Action"))
}

// saveFrame keeps about one screencast frame a second under SHOTS_DIR, as a
// local record of the challenges that were shown.
func (s *service) saveFrame(data string) {
	if s.cfg.shotsDir == "" {
		return
	}
	now := time.Now().UnixNano()
	if now-s.lastShot.Load() < int64(900*time.Millisecond) {
		return
	}
	s.lastShot.Store(now)
	raw, err := base64.StdEncoding.DecodeString(data)
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(s.cfg.shotsDir, fmt.Sprintf("%s-%d.jpg", s.cfg.server, now)), raw, 0o640)
}

// pruneShots deletes frames older than SHOTS_KEEP.
func (s *service) pruneShots() {
	if s.cfg.shotsDir == "" {
		return
	}
	entries, err := os.ReadDir(s.cfg.shotsDir)
	if err != nil {
		return
	}
	cutoff := time.Now().Add(-s.cfg.shotsKeep)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".jpg") {
			continue
		}
		if info, err := entry.Info(); err == nil && info.ModTime().Before(cutoff) {
			_ = os.Remove(filepath.Join(s.cfg.shotsDir, entry.Name()))
		}
	}
}

// solveTracker decides which of the tokens the page holds is worth asking the
// WAF about. A solve is something a human did: a token seen before the first
// click is never one (the page obtains and refreshes a token by itself), and
// after it only a token that changed since is a candidate.
type solveTracker struct {
	// seen is the last token that was ruled out: held before any click, or
	// already answered for by the WAF.
	seen    string
	clicked bool
	// waited counts the polls a candidate was held back for the widget to
	// report success, which it does a moment after it stores the token.
	waited int
}

// solveGrace is how many polls a changed token waits for the widget's success
// signal before the WAF is asked anyway.
const solveGrace = 3

// candidate reports whether token should be probed now.
func (t *solveTracker) candidate(token string, widgetSolved bool) bool {
	if token == "" || token == t.seen {
		return false
	}
	if !t.clicked {
		t.seen = token
		return false
	}
	if !widgetSolved {
		if t.waited++; t.waited < solveGrace {
			return false
		}
	}
	return true
}

// answered records that the WAF gave its verdict on token.
func (t *solveTracker) answered(token string) {
	t.seen, t.waited = token, 0
}

const (
	captchaAckProtocol     = "captcha-ack-v1"
	captchaResultAckWait   = 2 * time.Second
	captchaResultSendLimit = 3
)

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 64 << 10,
	Subprotocols:    []string{captchaAckProtocol},
	// Callers are other services, not browsers; ALLOW_FROM is the gate.
	CheckOrigin: func(*http.Request) bool { return true },
}

func send(conn *websocket.Conn, m message) error {
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	return conn.WriteJSON(m)
}

// A connection carries one result. Retries use its original expiry and stop
// when this connection closes, so a failed handoff cannot replay across solves.
func deliverCaptchaResult(write func(message) error, token string, expires time.Time, ack, gone <-chan struct{}, wait time.Duration) error {
	for attempt := 0; attempt < captchaResultSendLimit; attempt++ {
		select {
		case <-gone:
			return errors.New("connection closed before verification result was confirmed")
		default:
		}
		seconds := int(time.Until(expires) / time.Second)
		if seconds <= 0 {
			return errors.New("verification result expired before delivery")
		}
		if err := write(message{Type: "token", Data: token, TTLSeconds: seconds}); err != nil {
			return errors.New("verification result write failed")
		}
		if ack == nil {
			return nil
		}
		timer := time.NewTimer(wait)
		select {
		case <-ack:
			timer.Stop()
			return nil
		case <-gone:
			timer.Stop()
			select {
			case <-ack:
				return nil
			default:
				return errors.New("connection closed before verification result was confirmed")
			}
		case <-timer.C:
		}
	}
	return errors.New("verification result acknowledgement timed out")
}

func (s *service) handleWS(w http.ResponseWriter, r *http.Request) {
	if !s.cfg.allowed(r.RemoteAddr) {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetReadLimit(1024)

	// Every session is a new solve. The backend keeps the solved token and
	// only comes here when it has none it can use.
	if !s.solving.TryLock() {
		_ = send(conn, message{Type: "busy", Status: "another solve is in progress"})
		return
	}
	s.busy.Store(true)
	defer func() {
		s.busy.Store(false)
		s.solving.Unlock()
	}()
	s.solve(conn)
}

// solve runs one session: screencast out, clicks in, until the challenge is
// solved, the caller leaves, or it idles too long. Every write to conn
// happens on this goroutine.
func (s *service) solve(conn *websocket.Conn) {
	started := time.Now()
	fail := func(reason string, err error) {
		log.Printf("solve failed: %s: %v", reason, err)
		_ = send(conn, message{Type: "error", Status: reason})
	}
	s.pruneShots()

	sigCtx, cancelSig := context.WithTimeout(context.Background(), 15*time.Second)
	cookies, err := s.signedCookies(sigCtx)
	cancelSig()
	if err != nil {
		fail("signature_failed", err)
		return
	}
	height, err := s.loadChallenge(cookies)
	if err != nil {
		fail("challenge_load_failed", err)
		return
	}
	cookie := cookieHeader(cookies)
	tracker := solveTracker{}
	tracker.seen, _ = s.wafToken()
	transient := 0

	ctx, cancel := context.WithCancel(s.browser)
	defer cancel()
	frames := make(chan string, 1)
	chromedp.ListenTarget(ctx, func(ev any) {
		frame, ok := ev.(*page.EventScreencastFrame)
		if !ok {
			return
		}
		// Keep only the newest frame for a slow reader.
		select {
		case <-frames:
		default:
		}
		select {
		case frames <- frame.Data:
		default:
		}
		go func(id int64) {
			ackCtx, cancelAck := context.WithTimeout(s.browser, 3*time.Second)
			defer cancelAck()
			_ = chromedp.Run(ackCtx, page.ScreencastFrameAck(id))
		}(frame.SessionID)
	})
	if err := chromedp.Run(ctx, page.StartScreencast().WithFormat(page.ScreencastFormatJpeg).WithQuality(70).
		WithMaxWidth(int64(s.cfg.width)).WithMaxHeight(int64(height)).WithEveryNthFrame(1)); err != nil {
		fail("screencast_failed", err)
		return
	}
	defer func() {
		stopCtx, cancelStop := context.WithTimeout(s.browser, 3*time.Second)
		defer cancelStop()
		_ = chromedp.Run(stopCtx, page.StopScreencast())
	}()

	// Clicks and delivery acknowledgements in. The reader never writes.
	clicked := make(chan struct{}, 1)
	gone := make(chan struct{})
	var resultAck chan struct{}
	if conn.Subprotocol() == captchaAckProtocol {
		resultAck = make(chan struct{}, 1)
	}
	go func() {
		defer close(gone)
		var last time.Time
		for {
			var m message
			if err := conn.ReadJSON(&m); err != nil {
				return
			}
			if m.Type == "token_ack" && resultAck != nil {
				select {
				case resultAck <- struct{}{}:
				default:
				}
				continue
			}
			if m.Type != "click" || time.Since(last) < 50*time.Millisecond {
				continue
			}
			if m.X < 0 || m.Y < 0 || m.X > float64(s.cfg.width) || m.Y > float64(height) {
				continue
			}
			last = time.Now()
			clickCtx, cancelClick := context.WithTimeout(s.browser, 5*time.Second)
			_ = chromedp.Run(clickCtx, chromedp.MouseClickXY(m.X, m.Y, chromedp.ButtonType(input.Left)))
			cancelClick()
			select {
			case clicked <- struct{}{}:
			default:
			}
		}
	}()

	poll := time.NewTicker(time.Second)
	defer poll.Stop()
	idle := time.NewTimer(s.cfg.idleTimeout)
	defer idle.Stop()
	limit := time.NewTimer(s.cfg.solveTimeout)
	defer limit.Stop()
	for {
		select {
		case <-gone:
			log.Printf("solve abandoned after %s", time.Since(started).Round(time.Second))
			return
		case data := <-frames:
			if send(conn, message{Type: "frame", Data: data, Width: s.cfg.width, Height: height}) != nil {
				return
			}
			s.saveFrame(data)
		case <-clicked:
			tracker.clicked = true
			idle.Reset(s.cfg.idleTimeout)
		case <-idle.C:
			fail("idle_timeout", errors.New("no click for "+s.cfg.idleTimeout.String()))
			return
		case <-limit.C:
			fail("timeout", errors.New("not solved in "+s.cfg.solveTimeout.String()))
			return
		case <-poll.C:
			token, widgetSolved := s.wafToken()
			if !tracker.candidate(token, widgetSolved) {
				continue
			}
			accepted, decided := s.tokenAccepted(token, cookie)
			if !decided {
				// The probe said nothing about the token; ask again, a few times.
				if transient++; transient >= 5 {
					fail("probe_failed", errors.New("the token probe got no verdict"))
					return
				}
				continue
			}
			tracker.answered(token)
			transient = 0
			if !accepted {
				continue
			}
			if !widgetSolved {
				log.Printf("token accepted without the widget's success signal")
			}
			expires := time.Now().Add(s.cfg.tokenTTL)
			log.Printf("solved in %s: token valid for %s", time.Since(started).Round(time.Second), s.cfg.tokenTTL)
			if err := deliverCaptchaResult(func(m message) error { return send(conn, m) }, token, expires, resultAck, gone, captchaResultAckWait); err != nil {
				fail("verification_lost", err)
				return
			}
			s.solved.set(time.Until(expires))
			if resultAck != nil {
				log.Print("captcha result acknowledged by toolbox")
			}
			if err := send(conn, message{Type: "solved", Status: "ok"}); err != nil {
				log.Print("captcha completion status write failed")
			}
			return
		}
	}
}

// debuggerURL asks the local Chromium for its DevTools WebSocket URL.
func debuggerURL(versionURL string) (string, error) {
	resp, err := http.Get(versionURL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var version struct {
		URL string `json:"webSocketDebuggerUrl"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&version); err != nil {
		return "", err
	}
	if version.URL == "" {
		return "", errors.New("no webSocketDebuggerUrl in the version answer")
	}
	return version.URL, nil
}

// watchBrowser ends the process when the local Chromium stops answering, so
// the container's restart policy brings the browser and the service back
// together. (A dead Chromium stays behind as a zombie of this process, so
// nothing outside can tell by its pid.)
func watchBrowser(versionURL string) {
	client := &http.Client{Timeout: 5 * time.Second}
	misses := 0
	for range time.Tick(10 * time.Second) {
		resp, err := client.Get(versionURL)
		if err == nil {
			_ = resp.Body.Close()
			misses = 0
			continue
		}
		if misses++; misses >= 3 {
			log.Fatalf("chromium stopped answering: %v", err)
		}
	}
}

func main() {
	cfg, err := loadConfig()
	if err != nil {
		log.Fatal(err)
	}
	if cfg.shotsDir != "" {
		if err := os.MkdirAll(cfg.shotsDir, 0o750); err != nil {
			log.Fatalf("SHOTS_DIR: %v", err)
		}
	}
	wsURL, err := debuggerURL(cfg.cdpURL)
	if err != nil {
		log.Fatalf("chromium: %v", err)
	}
	alloc, _ := chromedp.NewRemoteAllocator(context.Background(), wsURL)
	browser, _ := chromedp.NewContext(alloc)
	svc := &service{cfg: cfg, browser: browser, http: &http.Client{Timeout: 20 * time.Second}}
	if err := chromedp.Run(browser,
		emulation.SetDeviceMetricsOverride(int64(cfg.width), int64(cfg.maxHeight), 1, true),
		chromedp.ActionFunc(func(c context.Context) error { return emulation.SetUserAgentOverride(cfg.userAgent).Do(c) }),
	); err != nil {
		log.Fatalf("chromium: %v", err)
	}

	go watchBrowser(cfg.cdpURL)

	mux := http.NewServeMux()
	mux.HandleFunc("/ws", svc.handleWS)
	mux.HandleFunc("/status", func(w http.ResponseWriter, _ *http.Request) {
		left := svc.solved.left()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"server": cfg.server, "has_token": left > 0, "ttl_seconds": int(left.Seconds()), "solving": svc.busy.Load(),
		})
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) })
	if len(cfg.allowFrom) == 0 {
		log.Printf("ALLOW_FROM is empty: any peer that reaches %s may open a solve session", cfg.listen)
	}
	log.Printf("inherit-captcha for %s on %s", cfg.server, cfg.listen)
	server := &http.Server{Addr: cfg.listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(server.ListenAndServe())
}
