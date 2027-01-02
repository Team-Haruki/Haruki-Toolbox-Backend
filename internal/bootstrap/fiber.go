package bootstrap

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincontent"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/sponsor"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/upload"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userauthorizesocial"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userprofile"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/middleware/compress"
	"github.com/gofiber/fiber/v3/middleware/logger"
	"github.com/valyala/fasthttp"
)

// requestHeaderBufferSize bounds the request line plus all headers. Fiber's
// 4 KiB default answers 431 to Hydra consent/login redirects: the challenge in
// the query is ~2.5 KiB and the browser adds Kratos and Hydra CSRF cookies on
// top of the identity headers Oathkeeper injects. fasthttp allocates a reader
// of this size per connection (pooled) and answers 431 when the header block
// does not fit.
const requestHeaderBufferSize = 32 << 10

// Server timeout defaults (backend.*_timeout_seconds). fasthttp applies them as
// follows, which is why handler run time is not limited by any of them:
//   - read: from the first byte of a request until its body is read;
//   - write: from the moment the handler returns until the response is written;
//   - idle: between requests on a keep-alive connection.
//
// Without them a stalled client holds its connection, read buffer and request
// body indefinitely, and Shutdown cannot reap idle keep-alive connections.
const (
	defaultServerReadTimeout  = 120 * time.Second
	defaultServerWriteTimeout = 60 * time.Second
	defaultServerIdleTimeout  = 120 * time.Second
)

// iOS proxy responses are the game server's encrypted octet-stream bodies:
// compressing them burns CPU and makes them slightly larger.
var uncompressedPathPrefixes = []string{"/ios/proxy/", "/api/ios/proxy/"}

// publicDataPathPrefixes are the public game data. What they answer ends with
// the next upload, and when the owner stops sharing it.
var publicDataPathPrefixes = []string{"/public/", "/api/public/"}

// Answers under these paths are the same for every visitor. They keep whatever
// cache policy their handler sets, or none.
var publicPathPrefixes = []string{
	"/api/misc/",
	"/api/sponsor/",
	"/api/health",
	"/api/haruki-bot-neo/status",
	"/ios/script/proxy-notify.js",
	"/api/ios/script/proxy-notify.js",
}

func newFiberApp(cfg harukiConfig.Config) (*fiber.App, func() error, error) {
	app := fiber.New(fiberConfig(cfg))
	app.Server().HeaderReceived = requestBodyLimits(uploadBodyLimit(cfg))
	app.Server().ErrorHandler = answerRefusedRequests(app.Server().ErrorHandler)

	app.Use(recoverPanics)
	app.Use(harukiAPIHelper.AssignRequestID)
	app.Use(compress.New(compress.Config{Level: compress.LevelBestSpeed, Next: skipCompression}))
	app.Use(cspMiddleware(cfg))
	app.Use(privateByDefault)

	closeAccessLogFile, err := configureAccessLog(app, cfg)
	if err != nil {
		return nil, nil, err
	}
	// After the access log, so that a panic or a refusal is logged like any
	// answer.
	app.Use(recoverPanics)
	// After recoverPanics, which logs a panic itself.
	app.Use(harukiAPIHelper.LogInternalErrors)
	app.Use(refuseDotSegments)
	app.Use(refuseEncodedBody)
	// Routes that need more time, or that limit their work themselves, say so
	// where they are registered.
	app.Use(harukiAPIHelper.RequestDeadline(harukiAPIHelper.DefaultRequestTimeout))
	return app, closeAccessLogFile, nil
}

// newInternalFiberApp builds the app of backend.internal_port. It is set up like
// the public one, but every body is small: what takes more is not served there.
func newInternalFiberApp(cfg harukiConfig.Config) (*fiber.App, func() error, error) {
	app, closeAccessLogFile, err := newFiberApp(cfg)
	if err != nil {
		return nil, nil, err
	}
	app.Server().HeaderReceived = func(*fasthttp.RequestHeader) fasthttp.RequestConfig {
		return fasthttp.RequestConfig{MaxRequestBodySize: defaultRequestBodyLimit}
	}
	return app, closeAccessLogFile, nil
}

// refuseDotSegments answers a path with a "." or ".." segment as it answers a
// path that nothing serves. The proxy in front decides by the path as it was
// sent who may ask for what, and it has no rule for some of our paths at all.
// A router that resolves such segments serves another path than the one the
// proxy let in. Fiber resolves them from v3.6.0 on. No documented client sends
// them.
func refuseDotSegments(c fiber.Ctx) error {
	if hasDotSegment(c.Request().URI().PathOriginal()) {
		return fiber.ErrNotFound
	}
	return c.Next()
}

func hasDotSegment(path []byte) bool {
	for segment := range bytes.SplitSeq(path, []byte{'/'}) {
		if isDotSegment(segment) {
			return true
		}
	}
	return false
}

// isDotSegment reports whether segment is "." or "..", with each dot written
// as it is or as %2e.
func isDotSegment(segment []byte) bool {
	dots := 0
	for len(segment) > 0 {
		switch {
		case segment[0] == '.':
			segment = segment[1:]
		case len(segment) >= 3 && segment[0] == '%' && segment[1] == '2' && (segment[2] == 'e' || segment[2] == 'E'):
			segment = segment[3:]
		default:
			return false
		}
		dots++
	}
	return dots == 1 || dots == 2
}

// refuseEncodedBody answers 415 to a request body with a coding other than
// identity. Fiber's c.Body() and c.Bind().Body() decode Content-Encoding on
// their own, so BodyLimit and the per-route limits, which count bytes on the
// wire, would not bound what a handler receives. No documented client
// compresses its requests.
func refuseEncodedBody(c fiber.Ctx) error {
	if !harukiAPIHelper.RequestBodyIsPlain(c) {
		return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusUnsupportedMediaType, "content encoding is not supported", nil)
	}
	return c.Next()
}

// defaultRequestBodyLimit covers every method and every path, known or not,
// without a limit of its own. Those routes take small JSON or form bodies, or a
// game request that is passed on; the largest are a few KiB. fasthttp allocates
// the whole Content-Length when it has read the headers, before routing, any
// login check and the first byte of the body, so a route that needs more is
// named in requestBodyLimit.
const defaultRequestBodyLimit = 1 << 20

// uploadBodyLimit is what a route that takes a game document accepts.
func uploadBodyLimit(cfg harukiConfig.Config) int {
	return cfg.UploadLimits.OrDefault().MaxBodyMiB << 20
}

// requestBodyLimits applies request-specific limits before fasthttp reads
// either fixed-length or chunked bodies.
func requestBodyLimits(uploadLimit int) func(*fasthttp.RequestHeader) fasthttp.RequestConfig {
	return func(header *fasthttp.RequestHeader) fasthttp.RequestConfig {
		return fasthttp.RequestConfig{MaxRequestBodySize: requestBodyLimit(header, uploadLimit)}
	}
}

// requestBodyLimit matches Fiber's case-insensitive, trailing-slash-tolerant
// routing against the same original URI path Fiber uses.
func requestBodyLimit(header *fasthttp.RequestHeader, uploadLimit int) int {
	if !header.IsPost() && !header.IsPut() {
		return defaultRequestBodyLimit
	}
	var uri fasthttp.URI
	if uri.Parse(header.Host(), header.RequestURI()) != nil {
		return defaultRequestBodyLimit
	}
	path := strings.ToLower(strings.TrimRight(string(uri.PathOriginal()), "/"))
	if id, hasID := strings.CutPrefix(path, admincontent.FriendLinkAdminPath+"/"); (header.IsPost() && path == admincontent.FriendLinkAdminPath) || (header.IsPut() && hasID && !strings.Contains(id, "/")) {
		return admincontent.FriendLinkBodyLimit
	}
	if header.IsPost() {
		if limit, ok := upload.GameDataBodyLimit(path, uploadLimit); ok {
			return limit
		}
		if path == oauth2.LogoutPath+"/accept" || path == oauth2.LogoutPath+"/reject" {
			return oauth2.LogoutRequestBodyLimit
		}
		if secret, ok := strings.CutPrefix(path, sponsor.AfdianCallbackPath+"/"); path == sponsor.AfdianCallbackPath || (ok && !strings.Contains(secret, "/")) {
			return sponsor.AfdianCallbackBodyLimit
		}
	}
	if rest, ok := strings.CutPrefix(path, "/api/user/"); ok {
		userID, route, _ := strings.Cut(rest, "/")
		if userID != "" && route == userprofile.ProfileRouteSegment && header.IsPut() {
			return userprofile.ProfileRequestBodyLimit
		}
		action, id, hasID := strings.Cut(route, "/")
		if userID != "" && action == userauthorizesocial.RouteSegment && ((!hasID && header.IsPost()) || (id != "" && !strings.Contains(id, "/"))) {
			return userauthorizesocial.RequestBodyLimit
		}
	}
	return defaultRequestBodyLimit
}

func fiberConfig(cfg harukiConfig.Config) fiber.Config {
	return fiber.Config{
		BodyLimit:      uploadBodyLimit(cfg),
		ReadBufferSize: requestHeaderBufferSize,
		ReadTimeout:    secondsOrDefault(cfg.Backend.ReadTimeoutSeconds, defaultServerReadTimeout),
		WriteTimeout:   secondsOrDefault(cfg.Backend.WriteTimeoutSeconds, defaultServerWriteTimeout),
		IdleTimeout:    secondsOrDefault(cfg.Backend.IdleTimeoutSeconds, defaultServerIdleTimeout),
		JSONEncoder:    jsoncodec.Marshal,
		JSONDecoder:    jsoncodec.Unmarshal,
		ProxyHeader:    cfg.Backend.ProxyHeader,
		TrustProxy:     cfg.Backend.EnableTrustProxy,
		TrustProxyConfig: fiber.TrustProxyConfig{
			Proxies: cfg.Backend.TrustProxies,
		},
		// Validate the resolved client IP. Without this, a forwarded-header IP is
		// returned verbatim, letting a client spoof c.IP() (used for rate-limit
		// keys, audit logs, and upstream X-Forwarded-For). Deployments must also
		// keep trusted_proxies scoped to the actual edge proxy, not broad ranges.
		EnableIPValidation: true,
	}
}

func secondsOrDefault(seconds int, fallback time.Duration) time.Duration {
	if seconds <= 0 {
		return fallback
	}
	return time.Duration(seconds) * time.Second
}

func skipCompression(c fiber.Ctx) bool {
	return hasAnyPrefix(c.Path(), uncompressedPathPrefixes)
}

// privateByDefault keeps every answer out of shared and on-disk caches unless
// its path is public or its handler sets another policy. Many of these answers
// belong to one user under a URL that is the same for all of them
// (/api/user/me), and a CDN does not key on the session cookie. A cache may keep
// public game data, but asks here before it serves it, whatever the status: a
// 404 becomes an answer as soon as the owner shares.
func privateByDefault(c fiber.Ctx) error {
	switch {
	case hasAnyPrefix(c.Path(), publicDataPathPrefixes):
		c.Set(fiber.HeaderCacheControl, "no-cache")
	case !hasAnyPrefix(c.Path(), publicPathPrefixes):
		c.Set(fiber.HeaderCacheControl, "private, no-store")
	}
	return c.Next()
}

func hasAnyPrefix(path string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool { return strings.HasPrefix(path, prefix) })
}

func cspMiddleware(cfg harukiConfig.Config) fiber.Handler {
	return func(c fiber.Ctx) error {
		nonceBytes := make([]byte, 16)
		if _, err := rand.Read(nonceBytes); err != nil {
			return err
		}
		nonce := base64.StdEncoding.EncodeToString(nonceBytes)

		var cspConnectSrc strings.Builder
		cspConnectSrc.WriteString("'self'")
		for _, src := range cfg.Backend.CSPConnectSrc {
			cspConnectSrc.WriteString(" " + src)
		}

		c.Set("Content-Security-Policy",
			"default-src 'self'; "+
				"script-src 'self' https://challenges.cloudflare.com 'nonce-"+nonce+"'; "+
				"frame-src https://challenges.cloudflare.com; "+
				"style-src 'self' 'unsafe-inline'; "+
				"img-src 'self' data: https:; "+
				"connect-src "+cspConnectSrc.String()+"; "+
				"object-src 'none'; "+
				"base-uri 'self'; "+
				"form-action 'self';",
		)
		c.Locals("cspNonce", nonce)
		return c.Next()
	}
}

// responseSize does not ask for the body of an answer that is sent from a file:
// Body() would read all of it into memory first.
func responseSize(response *fasthttp.Response) int {
	if response.IsBodyStream() {
		return max(response.Header.ContentLength(), 0)
	}
	return len(response.Body())
}

// accessLogRequestIDTag is ${requestID} in backend.access_log: the ID the answer
// carries. ${clientRequestID} is what the client sent, "-" without one.
const accessLogRequestIDTag = "requestID"

func configureAccessLog(app *fiber.App, cfg harukiConfig.Config) (func() error, error) {
	if cfg.Backend.AccessLog == "" {
		return func() error { return nil }, nil
	}

	loggerConfig := logger.Config{
		Format:     cfg.Backend.AccessLog,
		TimeFormat: "2006-01-02 15:04:05",
		TimeZone:   "Local",
		CustomTags: map[string]logger.LogFunc{
			"bytesSent": func(output logger.Buffer, c fiber.Ctx, data *logger.Data, extra string) (int, error) {
				return output.WriteString(strconv.Itoa(responseSize(c.Response())))
			},
			accessLogRequestIDTag: func(output logger.Buffer, c fiber.Ctx, _ *logger.Data, _ string) (int, error) {
				return output.WriteString(harukiAPIHelper.RequestID(c))
			},
			"clientRequestID": func(output logger.Buffer, c fiber.Ctx, _ *logger.Data, _ string) (int, error) {
				return output.WriteString(cmp.Or(harukiAPIHelper.ClientRequestID(c), "-"))
			},
		},
	}

	// Route paths can carry credentials (iOS upload codes, the Afdian callback
	// secret) and ${url}/${queryParams} tags would add query strings, so every
	// access log entry passes through the redacting writer.
	loggerConfig.Stream = redact.Writer(os.Stdout)
	closeAccessLogFile := func() error { return nil }
	if cfg.Backend.AccessLogPath != "" {
		accessLogFile, err := os.OpenFile(cfg.Backend.AccessLogPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			return nil, fmt.Errorf("open access log file: %w", err)
		}
		closeAccessLogFile = accessLogFile.Close
		loggerConfig.Stream = redact.Writer(accessLogFile)
	}
	app.Use(logger.New(loggerConfig))
	app.Use(logRefusedStatus)
	return closeAccessLogFile, nil
}
