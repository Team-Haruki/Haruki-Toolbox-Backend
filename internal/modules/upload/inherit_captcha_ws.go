package upload

import (
	"context"
	"strings"
	"sync"
	"time"

	json "encoding/json/v2"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	"github.com/fasthttp/websocket"
	"github.com/gofiber/fiber/v3"
)

const (
	// captchaSessionMax bounds one captcha socket; the service ends an idle
	// or overlong solve earlier.
	captchaSessionMax = 6 * time.Minute
	// captchaClientReadLimit bounds a browser message (a click).
	captchaClientReadLimit = 512
	// captchaUpstreamReadLimit bounds a service message (a JPEG frame).
	captchaUpstreamReadLimit = 1 << 20
	// captchaControlMaxLen is the longest service message looked into for a
	// token; screencast frames are relayed without being parsed.
	captchaControlMaxLen = 8192
	// captchaClickInterval is the least time between two relayed clicks.
	captchaClickInterval = 50 * time.Millisecond
)

// captchaDialer reaches the captcha service directly (never through a proxy
// from the environment): it sits on the private network of the inherit egress.
var captchaDialer = websocket.Dialer{
	HandshakeTimeout: 10 * time.Second,
	ReadBufferSize:   64 << 10,
	WriteBufferSize:  1024,
}

// captchaSocketSet allows one captcha socket per user.
type captchaSocketSet struct {
	mu    sync.Mutex
	users map[string]struct{}
}

// reserve returns a release function, or nil when user already has a socket.
func (set *captchaSocketSet) reserve(user string) func() {
	set.mu.Lock()
	defer set.mu.Unlock()
	if _, taken := set.users[user]; taken {
		return nil
	}
	if set.users == nil {
		set.users = make(map[string]struct{})
	}
	set.users[user] = struct{}{}
	var once sync.Once
	return func() {
		once.Do(func() {
			set.mu.Lock()
			delete(set.users, user)
			set.mu.Unlock()
		})
	}
}

// captchaServiceMessage is what the backend reads of a service message.
type captchaServiceMessage struct {
	Type       string `json:"type"`
	Data       string `json:"data"`
	TTLSeconds int    `json:"ttl_seconds"`
}

// captchaTokenFrom reads a solved token out of a service message. The service
// reports it as {"type":"token","data":<token>,"ttl_seconds":N} right before
// "solved"; that message is for the backend alone and is never relayed.
func captchaTokenFrom(msg []byte) (token string, ttl time.Duration, ok bool) {
	if len(msg) > captchaControlMaxLen {
		return "", 0, false
	}
	var m captchaServiceMessage
	if err := json.Unmarshal(msg, &m); err != nil || m.Type != "token" {
		return "", 0, false
	}
	return m.Data, time.Duration(m.TTLSeconds) * time.Second, true
}

// handleCaptchaWS lets the owner of a job that waits in awaiting_captcha solve
// the game's WAF CAPTCHA. The challenge runs in a headless browser of the
// inherit-captcha service on the inherit egress; this socket relays its
// screencast to the owner and the owner's clicks back, from the same origin
// and session as the rest of the inherit UI, so the service is never exposed.
// The token the solve yields stops here: it goes into the shared cache the
// waiting jobs read, not to the browser.
func (s *inheritService) handleCaptchaWS(c fiber.Ctx) error {
	meta, p := captureMeta(c)
	if p != nil {
		return respondProblem(c, p)
	}
	if !websocket.FastHTTPIsWebSocketUpgrade(c.RequestCtx()) {
		return respondProblem(c, problem(fiber.StatusUpgradeRequired, "websocket_required", "需要 WebSocket 连接"))
	}
	rt := s.registry.awaitingCaptcha(meta.UserID)
	if rt == nil {
		return respondProblem(c, errCaptchaNotNeeded)
	}
	rt.mu.Lock()
	server := harukiUtils.SupportedInheritUploadServer(rt.job.Server)
	rt.mu.Unlock()
	upstream := s.captchaServiceURL(server)
	if upstream == "" {
		return respondProblem(c, errCaptchaUnavailable)
	}
	identityID, _ := c.Locals("identityID").(string)
	sessionID, _ := c.Locals("kratosSessionID").(string)
	sessionCtx, cancel := context.WithTimeout(meta.context(context.Background()), 3*time.Second)
	active := s.wsSessionActive(sessionCtx, meta.UserID, strings.Clone(identityID), strings.Clone(sessionID))
	cancel()
	if !active {
		return respondProblem(c, errUnauthenticated)
	}
	release := s.captchaSockets.reserve(meta.UserID)
	if release == nil {
		return respondProblem(c, problem(fiber.StatusTooManyRequests, "websocket_limit", "当前连接数已达到上限"))
	}
	// fasthttp skips the hijack callback if it cannot send the 101 response.
	pending := time.AfterFunc(wsUpgradeTimeout, release)
	if err := inheritWSUpgrader.Upgrade(c.RequestCtx(), func(conn *websocket.Conn) {
		if !pending.Stop() {
			_ = conn.Close()
			return
		}
		defer release()
		s.serveCaptchaWS(conn, server, upstream)
	}); err != nil {
		if pending.Stop() {
			release()
		}
		// The upgrader has already written the error response.
		return nil
	}
	return nil
}

func captchaStatus(kind, status string) []byte {
	return []byte(`{"type":"` + kind + `","status":"` + status + `"}`)
}

func (s *inheritService) serveCaptchaWS(conn *websocket.Conn, server harukiUtils.SupportedInheritUploadServer, upstream string) {
	defer conn.Close()
	client := &wsConn{conn: conn}
	conn.SetReadLimit(captchaClientReadLimit)
	// Someone else solved it between the job's snapshot and this socket.
	if _, ok := s.freshWAFToken(server); ok {
		_ = client.writeRaw(captchaStatus("already_valid", "ok"))
		return
	}
	up, _, err := captchaDialer.Dial(upstream, nil)
	if err != nil {
		s.logger.Warnf("inherit captcha service unreachable server=%s", server)
		_ = client.writeRaw(captchaStatus("error", "captcha_service_unreachable"))
		return
	}
	defer up.Close()
	up.SetReadLimit(captchaUpstreamReadLimit)
	service := &wsConn{conn: up}

	done := make(chan struct{}, 2)
	// Service to browser: frames and status; the token stays here.
	go func() {
		defer func() { done <- struct{}{} }()
		for {
			kind, msg, err := up.ReadMessage()
			if err != nil {
				return
			}
			if kind != websocket.TextMessage {
				continue
			}
			if token, ttl, ok := captchaTokenFrom(msg); ok {
				if token == "" || len(token) > inheritWAFTokenMaxLen {
					continue
				}
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				err := s.storeWAFToken(ctx, server, token, ttl)
				cancel()
				if err != nil {
					s.logger.Warnf("inherit captcha token not cached server=%s", server)
					_ = client.writeRaw(captchaStatus("error", "token_store_failed"))
					return
				}
				s.logger.Infof("inherit captcha solved server=%s", server)
				continue
			}
			if client.writeRaw(msg) != nil {
				return
			}
		}
	}()
	// Browser to service: clicks.
	go func() {
		defer func() { done <- struct{}{} }()
		var last time.Time
		for {
			kind, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if kind != websocket.TextMessage || time.Since(last) < captchaClickInterval {
				continue
			}
			last = time.Now()
			if service.writeRaw(msg) != nil {
				return
			}
		}
	}()

	ping := time.NewTicker(wsPingInterval)
	defer ping.Stop()
	limit := time.NewTimer(captchaSessionMax)
	defer limit.Stop()
	for {
		select {
		case <-done:
			return
		case <-limit.C:
			_ = client.writeRaw(captchaStatus("error", "timeout"))
			return
		case <-ping.C:
			if client.control(websocket.PingMessage, nil) != nil {
				return
			}
		}
	}
}
