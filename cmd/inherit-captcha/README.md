# inherit-captcha

Project SEKAI JP puts its inherit endpoints behind an AWS WAF CAPTCHA. AWS WAF
only accepts a solve made on the game's own domain, and the token it issues is
bound to the address that solved it. This service is how a toolbox user solves
it anyway: a headless Chromium **on the inherit egress** loads the real
challenge page, the service streams it over a WebSocket (CDP screencast) and
replays the clicks it gets back, and when the challenge is solved it reports
the `aws-waf-token` to its caller.

The caller is the toolbox backend (`GET /api/inherit/captcha/ws` proxies here).
The backend keeps the token (`inherit:waf-token:<server>` in Redis) and sends it
on the gated inherit calls; the browser never sees it. The service holds no
game secrets and no toolbox credentials.

It is a nested module (its own `go.mod`), so chromedp stays out of the
backend's module. `go test ./...` at the repository root does not cover it; run
it here.

## WebSocket (`GET /ws`)

Service to caller:

| `type` | fields | meaning |
|---|---|---|
| `frame` | `data` (base64 JPEG), `width`, `height` | the challenge as it looks now |
| `token` | `data`, `ttl_seconds` | the solved token, for the backend only |
| `solved` | | the challenge is solved (follows `token`) |
| `busy` | | another solve is in progress; try again shortly |
| `error` | `status` | `signature_failed`, `challenge_load_failed`, `screencast_failed`, `idle_timeout`, `timeout`, `probe_failed`, `verification_lost` |

Caller to service: `{"type":"click","x":N,"y":N}`, in frame pixels.

With the `captcha-ack-v1` subprotocol, the backend sends
`{"type":"token_ack"}` after caching the result. The service waits two
seconds for an acknowledgement after each of at most three sends on the
same socket. It sends the remaining TTL on each attempt. The backend
acknowledges duplicates without refreshing the cache entry. The service
sends `solved` after the acknowledgement or reports `verification_lost`
if it cannot finish delivery. Connections without the subprotocol use a
single send.

One solve runs at a time. A session ends when the challenge is solved, the
caller leaves, nobody clicked for `IDLE_TIMEOUT`, or `SOLVE_TIMEOUT` passed.
A token counts as solved once the WAF lets a probe call with a made-up
transfer code through.

`GET /status` answers `{"server","has_token","ttl_seconds","solving"}`,
`GET /health` answers `ok`.

## Configuration (environment)

| name | default | |
|---|---|---|
| `LISTEN` | `:8900` | |
| `ALLOW_FROM` | empty (anyone) | addresses and CIDR prefixes that may open `/ws` |
| `SERVER` | `jp` | names the saved frames and `/status` |
| `TOKEN_TTL` | `45s` | how long the backend may reuse a solved token |
| `IDLE_TIMEOUT` / `SOLVE_TIMEOUT` | `90s` / `4m` | |
| `SOLVE_LOCALE` | `zh-CN` | language the challenge is rendered in |
| `SHOTS_DIR` / `SHOTS_KEEP` | empty / `168h` | keep about one frame a second of each session, for this long |
| `VIEWPORT_WIDTH` / `VIEWPORT_MAX_HEIGHT` | `400` / `760` | the page is sized to the challenge, up to this |
| `GAME_HOST`, `SIGNATURE_URL`, `CHALLENGE_PATH`, `CHALLENGE_LANG`, `APP_VERSION`, `UA`, `CDP_URL` | | game and browser endpoints |

`CHALLENGE_PATH` and `CHALLENGE_LANG` are constants of the 7.1.x JP client;
check them against the client after a game update.

## Deploying

Build the image from this directory and run it on the inherit egress node;
`docker-compose.example.yml` is a starting point. The image is headless
Chromium, CJK fonts and the service; the service exits when Chromium stops
answering, so run it with a restart policy. It runs as uid 10001: a host
directory mounted over `/shots` must be writable by that uid. Publish the port on a private address,
set `ALLOW_FROM` to the backend's address, and point the backend's
`inherit_captcha_service_url` at it (`ws://<address>:<port>`).
