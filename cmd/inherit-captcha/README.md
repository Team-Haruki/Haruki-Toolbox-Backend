# inherit-captcha

Headless-Chromium service that lets a human solve Project SEKAI's AWS WAF
CAPTCHA on the real game domain from the **inherit egress**, streaming the
challenge to the browser over a WebSocket (CDP screencast) and replaying
clicks. On success it writes the `aws-waf-token` to the shared Redis key the
toolbox backend reads (`inherit:waf-token:<server>`), so every inherit call
from this egress reuses it until it expires. It holds **no game secrets** — it
only drives the human solve and the token.

Nested module (its own `go.mod`): keeps chromedp out of the backend's main
module. Deploy its container **on the inherit egress node** so the WAF sees the
same IP the backend's inherit calls use.

## Endpoints
- `GET /ws` — WebSocket. Server→client `{"type":"frame","data":<base64 jpeg>}`
  (screencast), `{"type":"solved"}` / `{"type":"already_valid"}` / `{"type":"busy"}`.
  Client→server `{"type":"click","x":N,"y":N}`. One solve at a time; if a valid
  token is already cached it returns `already_valid` immediately.
- `GET /status` — `{"server","has_token","ttl_seconds"}`.
- `GET /health`.

## Config (env)
`LISTEN`, `REDIS_ADDR`, `REDIS_PASSWORD`, `SERVER` (jp/en), `TOKEN_TTL`,
`GAME_HOST`, `SIGNATURE_URL`, `CHALLENGE_PATH`, `CHALLENGE_LANG`, `SOLVE_LOCALE`
(default zh-CN), `SHOTS_DIR` (persist solved-challenge frames; empty disables).
