package upload

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	json "encoding/json/v2"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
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
	// captchaControlMaxLen bounds token decoding separately from screencast frames.
	captchaControlMaxLen = 8192
	// captchaClickInterval is the least time between two relayed clicks.
	captchaClickInterval = 50 * time.Millisecond
	captchaAckProtocol   = "captcha-ack-v1"
)

// captchaDialer reaches the captcha service directly (never through a proxy
// from the environment): it sits on the private network of the inherit egress.
var captchaDialer = websocket.Dialer{
	HandshakeTimeout: 10 * time.Second,
	ReadBufferSize:   64 << 10,
	WriteBufferSize:  1024,
	Subprotocols:     []string{captchaAckProtocol},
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

type captchaStatusMessage struct {
	Type   string `json:"type"`
	Status string `json:"status,omitempty"`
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
	identityID, sessionID = strings.Clone(identityID), strings.Clone(sessionID)
	sessionActive := func() bool {
		ctx, cancel := context.WithTimeout(meta.context(context.Background()), 3*time.Second)
		defer cancel()
		return s.wsSessionActive(ctx, meta.UserID, identityID, sessionID)
	}
	if !sessionActive() {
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
		// This runs on fasthttp's hijack goroutine, which no middleware covers.
		harukiBackground.Guard("inherit captcha websocket", func() { s.serveCaptchaWS(conn, server, upstream, sessionActive) })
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
	body, _ := json.Marshal(captchaStatusMessage{Type: kind, Status: status})
	return body
}

func (s *inheritService) serveCaptchaWS(conn *websocket.Conn, server harukiUtils.SupportedInheritUploadServer, upstream string, sessionActive func() bool) {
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
	up.SetReadLimit(captchaUpstreamReadLimit)
	service := &wsConn{conn: up}

	ctx, cancel := context.WithCancel(context.Background())
	resultDone := make(chan struct{})
	browserDone := make(chan struct{})
	defer func() {
		cancel()
		_ = up.Close()
		// The hijacked connection may ignore Close. End its reader before
		// fasthttp returns the connection buffers to the pool.
		_ = conn.SetReadDeadline(time.Now())
		_ = conn.Close()
		<-browserDone
		<-resultDone
	}()
	go func() {
		defer close(resultDone)
		harukiBackground.Guard("inherit captcha result relay", func() { s.relayCaptchaResult(ctx, client, service, server) })
	}()
	go func() {
		defer close(browserDone)
		harukiBackground.Guard("inherit captcha click relay", func() { relayCaptchaClicks(conn, service) })
	}()

	ping := time.NewTicker(s.captchaPingEvery)
	defer ping.Stop()
	limit := time.NewTimer(captchaSessionMax)
	defer limit.Stop()
	for {
		select {
		case <-resultDone:
			return
		case <-browserDone:
			return
		case <-limit.C:
			_ = client.writeRaw(captchaStatus("error", "timeout"))
			return
		case <-ping.C:
			if !sessionActive() || client.control(websocket.PingMessage, nil) != nil {
				return
			}
		}
	}
}

// relayCaptchaClicks forwards the browser's clicks to the service until either
// side is gone.
func relayCaptchaClicks(conn *websocket.Conn, service *wsConn) {
	var last time.Time
	for {
		kind, msg, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if kind != websocket.TextMessage || time.Since(last) < captchaClickInterval {
			continue
		}
		// The browser may send clicks. Token acknowledgements are sent
		// only by the backend after storing a result.
		var message captchaStatusMessage
		if err := json.Unmarshal(msg, &message); err != nil || message.Type != "click" {
			continue
		}
		last = time.Now()
		if service.writeRaw(msg) != nil {
			return
		}
	}
}

// relayCaptchaResult forwards challenge frames and decides the outcome shown
// to the browser from the result the backend actually stored.
func (s *inheritService) relayCaptchaResult(ctx context.Context, client, service *wsConn, server harukiUtils.SupportedInheritUploadServer) {
	stored := false
	finish := func(reason string) {
		if ctx.Err() != nil {
			return
		}
		if stored {
			_ = client.writeRaw(captchaStatus("solved", "ok"))
			return
		}
		s.logger.Warnf("inherit captcha result lost server=%s reason=%s", server, reason)
		_ = client.writeRaw(captchaStatus("error", "verification_lost"))
	}
	for {
		kind, msg, err := service.conn.ReadMessage()
		if err != nil {
			reason := "service_read_failed"
			var closed *websocket.CloseError
			if errors.As(err, &closed) {
				reason = "service_close_" + strconv.Itoa(closed.Code)
			}
			finish(reason)
			return
		}
		if kind != websocket.TextMessage {
			continue
		}
		var header captchaStatusMessage
		if err := json.Unmarshal(msg, &header); err != nil {
			finish("invalid_message")
			return
		}
		switch header.Type {
		case "frame":
			if client.writeRaw(msg) != nil {
				return
			}
		case "token":
			if !stored {
				token, ttl, ok := captchaTokenFrom(msg)
				if !ok || token == "" || len(token) > inheritWAFTokenMaxLen {
					finish("invalid_result")
					return
				}
				// A verified result that arrived just before the browser
				// disconnected can still resume the waiting job.
				storeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				err := s.storeWAFToken(storeCtx, server, token, ttl)
				cancel()
				if err != nil {
					s.logger.Warnf("inherit captcha token not cached server=%s", server)
					_ = client.writeRaw(captchaStatus("error", "verification_lost"))
					return
				}
				stored = true
				s.logger.Infof("inherit captcha solved server=%s", server)
			}
			// There is one result per socket. Confirm repeated deliveries
			// without writing the token again or extending its expiry.
			if service.conn.Subprotocol() == captchaAckProtocol {
				if err := service.writeRaw(captchaStatus("token_ack", "")); err != nil {
					s.logger.Warnf("inherit captcha acknowledgement write failed server=%s", server)
					finish("acknowledgement_write_failed")
					return
				}
			}
		case "solved":
			finish("missing_result")
			return
		case "busy", "error":
			if stored {
				finish("service_ended_after_result")
			} else {
				_ = client.writeRaw(captchaStatus(header.Type, header.Status))
			}
			return
		}
	}
}
