package upload

import (
	"strings"

	"github.com/fasthttp/websocket"
	"github.com/gofiber/fiber/v3"
)

// handleCaptchaWS proxies the captcha screencast WebSocket to the
// inherit-captcha service on the inherit egress, so the owner solves the
// challenge from the same origin and session as the rest of the inherit UI
// without the service being exposed publicly. The service streams JPEG frames
// and receives clicks; the backend relays both verbatim.
func (s *inheritService) handleCaptchaWS(c fiber.Ctx) error {
	if _, p := captureMeta(c); p != nil {
		return respondProblem(c, p)
	}
	base := strings.TrimSpace(s.deps.InheritCaptchaServiceURL)
	if base == "" {
		return respondProblem(c, errVaultUnavailable)
	}
	if !websocket.FastHTTPIsWebSocketUpgrade(c.RequestCtx()) {
		return respondProblem(c, problem(fiber.StatusUpgradeRequired, "websocket_required", "需要 WebSocket 连接"))
	}
	upstream := strings.TrimRight(base, "/") + "/ws"
	return inheritWSUpgrader.Upgrade(c.RequestCtx(), func(client *websocket.Conn) {
		defer client.Close()
		client.SetReadLimit(1 << 20)
		up, _, err := websocket.DefaultDialer.Dial(upstream, nil)
		if err != nil {
			_ = client.WriteJSON(map[string]string{"type": "error", "status": "captcha_service_unreachable"})
			return
		}
		defer up.Close()
		up.SetReadLimit(1 << 20)
		done := make(chan struct{}, 2)
		go relayWS(up, client, done)
		go relayWS(client, up, done)
		<-done
	})
}

// relayWS copies messages from src to dst until either side errors.
func relayWS(dst, src *websocket.Conn, done chan<- struct{}) {
	for {
		mt, msg, err := src.ReadMessage()
		if err != nil {
			done <- struct{}{}
			return
		}
		if err := dst.WriteMessage(mt, msg); err != nil {
			done <- struct{}{}
			return
		}
	}
}
