// inherit-captcha-service drives a headless Chromium on the inherit egress to
// let a human solve the game's AWS WAF CAPTCHA, streaming the challenge to the
// browser over a WebSocket (screencast) and replaying clicks. On success it
// reads the aws-waf-token and stores it in the shared Redis key the backend
// reads, so every inherit call from this egress reuses it until it expires.
//
// It holds NO game secrets: it only drives the human solve and the token.
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
	"github.com/gorilla/websocket"
	"github.com/redis/go-redis/v9"
)

var (
	gameHost     = env("GAME_HOST", "production-game-api.sekai.colorfulpalette.org")
	sigURL       = env("SIGNATURE_URL", "https://issue.sekai.colorfulpalette.org/api/signature")
	challengePath = env("CHALLENGE_PATH", "/5976531ca8df6f0921400589abb9abce")
	challengeLang = env("CHALLENGE_LANG", "ja-JP")
	solveLocale  = env("SOLVE_LOCALE", "zh-CN")
	cdpVersionURL = env("CDP_URL", "http://127.0.0.1:9222/json/version")
	redisAddr    = env("REDIS_ADDR", "127.0.0.1:6379")
	redisPass    = os.Getenv("REDIS_PASSWORD")
	server       = env("SERVER", "jp")
	tokenKey     = "inherit:waf-token:" + env("SERVER", "jp")
	tokenTTL     = durEnv("TOKEN_TTL", 45*time.Second)
	listenAddr   = env("LISTEN", ":8900")
	mobileUA     = env("UA", "Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Version/4.0 Chrome/130.0.0.0 Mobile Safari/537.36")
	shotsDir     = os.Getenv("SHOTS_DIR")
	vpW          = 440
	vpH          = 820
)

func env(k, d string) string { if v := os.Getenv(k); v != "" { return v }; return d }
func durEnv(k string, d time.Duration) time.Duration { if v := os.Getenv(k); v != "" { if x, e := time.ParseDuration(v); e == nil { return x } }; return d }

var (
	bctx  context.Context
	rdb   *redis.Client
	solveMu sync.Mutex // one headless solve session at a time
)

func challengeURL() string { return "https://" + gameHost + challengePath + "?lang=" + challengeLang }

const rerenderJS = `(function(loc){try{if(typeof AwsWafCaptcha==="undefined")return "sdk-not-loaded";var m=document.documentElement.outerHTML.match(/apiKey:\s*"([^"]+)"/);if(!m)return "no-apikey";document.body.innerHTML='<div id="cap2" style="padding:6px"></div>';AwsWafCaptcha.renderCaptcha(document.getElementById("cap2"),{apiKey:m[1],defaultLocale:loc,dynamicWidth:true,disableLanguageSelector:true,onSuccess:function(t){document.title="SOLVED";},onError:function(e){}});return "ok";}catch(e){return "err:"+e;}})(%Q)`

func signedCookies() []network.CookieParam {
	req, _ := http.NewRequest("POST", sigURL, nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, resp.Body)
	var cps []network.CookieParam
	for _, raw := range resp.Header["Set-Cookie"] {
		for _, seg := range strings.FieldsFunc(raw, func(r rune) bool { return r == ';' || r == ',' }) {
			seg = strings.TrimSpace(seg)
			n, v, ok := strings.Cut(seg, "=")
			if !ok {
				continue
			}
			switch strings.TrimSpace(n) {
			case "CloudFront-Policy", "CloudFront-Signature", "CloudFront-Key-Pair-Id", "CloudFront-Expires":
				cps = append(cps, network.CookieParam{Name: strings.TrimSpace(n), Value: v, Domain: gameHost, Path: "/", Secure: true})
			}
		}
	}
	return cps
}

func cookieHeader(cps []network.CookieParam) string {
	var p []string
	for _, c := range cps {
		p = append(p, c.Name+"="+c.Value)
	}
	return strings.Join(p, "; ")
}

func wsURL() string {
	resp, err := http.Get(cdpVersionURL)
	if err != nil {
		log.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	s := string(b)
	i := strings.Index(s, "ws://")
	j := strings.Index(s[i:], "\"")
	return s[i : i+j]
}

// navFresh loads a fresh challenge in the headless page and returns the signed
// cookies used (for the token probe).
func navFresh() []network.CookieParam {
	cps := signedCookies()
	ctx, cancel := context.WithTimeout(bctx, 25*time.Second)
	defer cancel()
	acts := []chromedp.Action{network.Enable(), page.Enable()}
	for _, cp := range cps {
		cp := cp
		acts = append(acts, chromedp.ActionFunc(func(c context.Context) error {
			return network.SetCookie(cp.Name, cp.Value).WithDomain(cp.Domain).WithPath("/").WithSecure(true).Do(c)
		}))
	}
	var rr string
	js := strings.Replace(rerenderJS, "%Q", "\""+solveLocale+"\"", 1)
	acts = append(acts, chromedp.Navigate(challengeURL()), chromedp.Sleep(4*time.Second), chromedp.Evaluate(js, &rr))
	_ = chromedp.Run(ctx, acts...)
	log.Printf("challenge re-rendered (%s): %s", solveLocale, rr)
	return cps
}

// tokenAccepted probes the inherit endpoint (with the signed cookies) to check
// whether tok is a working WAF token.
func tokenAccepted(tok, cookie string) bool {
	body, _ := base64.StdEncoding.DecodeString("/6O9YhTzP+c8ty/uImK+2w==")
	req, _ := http.NewRequest("POST", "https://"+gameHost+"/api/inherit/user/PROBEONLY00000001?isExecuteInherit=False", strings.NewReader(string(body)))
	req.Header.Set("Cookie", cookie)
	req.Header.Set("x-aws-waf-token", tok)
	req.Header.Set("X-App-Version", "7.1.1")
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Accept", "application/octet-stream")
	req.Header.Set("User-Agent", mobileUA)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	io.Copy(io.Discard, io.LimitReader(resp.Body, 256))
	return !(resp.StatusCode == 405 && resp.Header.Get("X-Amzn-Waf-Action") == "captcha")
}

func currentWAFToken() (string, time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	v, err := rdb.Get(ctx, tokenKey).Result()
	if err != nil {
		return "", 0
	}
	ttl, _ := rdb.TTL(ctx, tokenKey).Result()
	return v, ttl
}

func storeWAFToken(tok string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = rdb.Set(ctx, tokenKey, tok, tokenTTL).Err()
}

var lastShotNano int64

// saveFrame persists a captcha screencast frame (rate-limited to ~1/s) when
// SHOTS_DIR is set, so solved challenges leave an auditable local record.
func saveFrame(b64 string) {
	if shotsDir == "" {
		return
	}
	now := time.Now().UnixNano()
	if now-lastShotNano < int64(900*time.Millisecond) {
		return
	}
	lastShotNano = now
	data, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return
	}
	_ = os.MkdirAll(shotsDir, 0755)
	_ = os.WriteFile(fmt.Sprintf("%s/%s-%d.jpg", shotsDir, server, now), data, 0644)
}

var upgrader = websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}

type wsMsg struct {
	Type   string  `json:"type"`
	Data   string  `json:"data,omitempty"`
	X      float64 `json:"x,omitempty"`
	Y      float64 `json:"y,omitempty"`
	Status string  `json:"status,omitempty"`
}

// handleWS runs one solve session: screencast out, clicks in, token -> Redis.
func handleWS(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()

	// If a valid token already exists, no solve needed.
	if tok, ttl := currentWAFToken(); tok != "" && ttl > 5*time.Second {
		_ = conn.WriteJSON(wsMsg{Type: "already_valid", Status: "ok"})
		return
	}

	if !solveMu.TryLock() {
		_ = conn.WriteJSON(wsMsg{Type: "busy", Status: "another solve is in progress"})
		return
	}
	defer solveMu.Unlock()

	cps := navFresh()
	cookie := cookieHeader(cps)

	// screencast frames -> ws
	ctx, cancel := context.WithCancel(bctx)
	defer cancel()
	var lastTok string
	done := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(done) }) }

	chromedp.ListenTarget(ctx, func(ev interface{}) {
		if e, ok := ev.(*page.EventScreencastFrame); ok {
			_ = conn.WriteJSON(wsMsg{Type: "frame", Data: e.Data})
			saveFrame(e.Data)
			go func(sid int64) {
				c2, cancel2 := context.WithTimeout(bctx, 3*time.Second)
				defer cancel2()
				_ = chromedp.Run(c2, page.ScreencastFrameAck(sid))
			}(e.SessionID)
		}
	})
	_ = chromedp.Run(ctx, page.StartScreencast().WithFormat("jpeg").WithQuality(55).WithMaxWidth(int64(vpW)).WithMaxHeight(int64(vpH)).WithEveryNthFrame(1))

	// clicks in
	go func() {
		for {
			var m wsMsg
			if err := conn.ReadJSON(&m); err != nil {
				finish()
				return
			}
			if m.Type == "click" {
				c2, cancel2 := context.WithTimeout(bctx, 5*time.Second)
				_ = chromedp.Run(c2, chromedp.MouseClickXY(m.X, m.Y, chromedp.ButtonType(input.Left)))
				cancel2()
			}
		}
	}()

	// token poll
	go func() {
		t := time.NewTicker(1200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				c2, cancel2 := context.WithTimeout(bctx, 6*time.Second)
				var cs []*network.Cookie
				_ = chromedp.Run(c2, chromedp.ActionFunc(func(c context.Context) error { ck, e := network.GetCookies().Do(c); cs = ck; return e }))
				cancel2()
				for _, c := range cs {
					if c.Name == "aws-waf-token" && c.Value != "" && c.Value != lastTok {
						if tokenAccepted(c.Value, cookie) {
							lastTok = c.Value
							storeWAFToken(c.Value)
							_ = conn.WriteJSON(wsMsg{Type: "solved", Status: "ok"})
							log.Printf("solved: token stored in %s (ttl %s)", tokenKey, tokenTTL)
							finish()
							return
						}
					}
				}
			}
		}
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Minute):
	}
	_ = chromedp.Run(context.Background(), page.StopScreencast())
}

func main() {
	rdb = redis.NewClient(&redis.Options{Addr: redisAddr, Password: redisPass})
	alloc, _ := chromedp.NewRemoteAllocator(context.Background(), wsURL())
	ctx, _ := chromedp.NewContext(alloc)
	bctx = ctx
	_ = chromedp.Run(ctx, emulation.SetDeviceMetricsOverride(int64(vpW), int64(vpH), 1, true),
		chromedp.ActionFunc(func(c context.Context) error { return emulation.SetUserAgentOverride(mobileUA).Do(c) }))

	http.HandleFunc("/ws", handleWS)
	http.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		tok, ttl := currentWAFToken()
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"server": server, "has_token": tok != "", "ttl_seconds": int(ttl.Seconds())})
	})
	http.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	log.Printf("inherit-captcha-service on %s (redis %s, key %s)", listenAddr, redisAddr, tokenKey)
	log.Fatal(http.ListenAndServe(listenAddr, nil))
}
