package upload

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
	harukiSekai "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"
	harukiHttp "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/http"

	"github.com/gofiber/fiber/v3"
)

// The game's AWS WAF CAPTCHA can only be solved by a human, and the token AWS
// WAF issues is bound to the IP that solved it. The inherit's game calls go
// out from this backend's egress, so the challenge must be solved from that
// same egress for the token to be accepted. These endpoints serve the
// official challenge to the owner's browser while relaying every AWS WAF SDK
// request through the inherit egress:
//
//	GET  /api/inherit/captcha/:server            the challenge page, rewritten
//	ANY  /api/inherit/captcha/:server/awswaf/*   egress relay to AWS WAF (SSRF-locked)
//	POST /api/inherit/captcha/:server/token      cache the solved token
//
// The page rewrites the SDK's fetch/XMLHttpRequest calls to the awswaf relay,
// so the AWS WAF challenge and verify calls appear to AWS to come from the
// egress; the token the owner's solution yields (via the SDK onSuccess
// callback) is posted to the token endpoint and cached as the shared
// per-server token. The challenge-serving session carries the signed
// CloudFront cookies the game origin needs.

const (
	// captchaRelaySegment is the path segment under which the SDK relay lives.
	captchaRelaySegment = "awswaf"
	// awsWAFHostSuffix locks the relay's upstream to AWS WAF's own domains: a
	// user-supplied host is only ever proxied when it ends with this. The
	// host is never read from anywhere but the game's own challenge page and
	// the SDK's own requests.
	awsWAFHostSuffix    = ".awswaf.com"
	captchaRelayTimeout = 20 * time.Second
	captchaInputMaxLen  = 4096
)

var (
	// captchaAPIKeyRe and captchaSDKSrcRe read the two values the game's
	// challenge page carries: the AWS WAF integration apiKey and the SDK
	// script URL. Both are stable in the 7.1.x JP page; re-verify on a game
	// update (see pjsk-jp-waf-captcha).
	captchaAPIKeyRe = regexp.MustCompile(`apiKey:\s*"([^"]+)"`)
	captchaSDKSrcRe = regexp.MustCompile(`src="(https://[^"]*captcha-sdk\.awswaf\.com/[^"]+)"`)

	errCaptchaPageUnparseable = errors.New("captcha page: apiKey or SDK script not found")
)

// awsWAFHostAllowed reports whether host may be relayed to: an AWS WAF domain
// only. Anything else is refused, so the relay can never be pointed at an
// internal or attacker host (SSRF).
func awsWAFHostAllowed(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host == "" {
		return false
	}
	return host == "awswaf.com" || strings.HasSuffix(host, awsWAFHostSuffix)
}

type captchaPageData struct {
	APIKey string
	SDKURL string
}

// parseCaptchaPage reads the apiKey and SDK script URL from the game's
// challenge page.
func parseCaptchaPage(html []byte) (captchaPageData, error) {
	key := captchaAPIKeyRe.FindSubmatch(html)
	src := captchaSDKSrcRe.FindSubmatch(html)
	if key == nil || src == nil {
		return captchaPageData{}, errCaptchaPageUnparseable
	}
	return captchaPageData{APIKey: string(key[1]), SDKURL: string(src[1])}, nil
}

// relayPath turns an absolute AWS WAF URL into the relay path the browser
// calls instead (host and path under the relay segment), or "" when the URL
// is not an allowed AWS WAF URL.
func relayPath(base string, raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || !awsWAFHostAllowed(u.Host) {
		return ""
	}
	out := base + u.Host + u.EscapedPath()
	if u.RawQuery != "" {
		out += "?" + u.RawQuery
	}
	return out
}

// renderCaptchaPage builds the page served to the owner: it patches fetch and
// XMLHttpRequest so every AWS WAF request is relayed through relayBase, loads
// the SDK through the relay, renders the official challenge, and posts the
// resulting token to tokenPath.
func renderCaptchaPage(data captchaPageData, relayBase, tokenPath string) ([]byte, error) {
	sdk := relayPath(relayBase, data.SDKURL)
	if sdk == "" {
		return nil, errCaptchaPageUnparseable
	}
	// No backticks or template literals: the page is embedded in a Go string.
	page := "<!doctype html>\n" +
		"<meta charset=\"utf-8\">\n" +
		"<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n" +
		"<style>html,body{margin:0;padding:12px;font-family:sans-serif;text-align:center;background:#fff}</style>\n" +
		"<script>\n" +
		"(function(){\n" +
		"  var RELAY=" + jsString(relayBase) + ";\n" +
		"  var TOKEN=" + jsString(tokenPath) + ";\n" +
		"  function allowed(h){h=h.toLowerCase();return h===\"awswaf.com\"||h.slice(-" + fmt.Sprint(len(awsWAFHostSuffix)) + ")===" + jsString(awsWAFHostSuffix) + ";}\n" +
		"  function rewrite(u){try{var x=new URL(u,location.href);if(x.protocol===\"https:\"&&allowed(x.hostname)){return RELAY+x.hostname+x.pathname+x.search;}}catch(e){}return u;}\n" +
		"  var of=window.fetch;\n" +
		"  window.fetch=function(i,init){try{if(typeof i===\"string\"){i=rewrite(i);}else if(i&&i.url){i=new Request(rewrite(i.url),i);}}catch(e){}return of.call(this,i,init);};\n" +
		"  var oo=XMLHttpRequest.prototype.open;\n" +
		"  XMLHttpRequest.prototype.open=function(m,u){try{arguments[1]=rewrite(u);}catch(e){}return oo.apply(this,arguments);};\n" +
		"  function signal(s,e){try{if(window.parent&&window.parent!==window){window.parent.postMessage({source:\"haruki-captcha\",status:s,error:e?String(e):undefined},\"*\");}}catch(x){}}\n" +
		"  window.__harukiCaptcha={\n" +
		"    onSuccess:function(token){of.call(window,TOKEN,{method:\"POST\",headers:{\"Content-Type\":\"application/json\"},credentials:\"same-origin\",body:JSON.stringify({token:token})}).then(function(r){signal(r&&r.ok?\"success\":\"store_failed\");}).catch(function(){signal(\"store_failed\");});},\n" +
		"    onError:function(e){signal(\"error\",e);}\n" +
		"  };\n" +
		"})();\n" +
		"</script>\n" +
		"<script src=" + jsString(sdk) + " defer onerror=\"window.__harukiCaptcha.onError('script_load_failed')\"></script>\n" +
		"<div id=\"captcha\"></div>\n" +
		"<script>\n" +
		"window.addEventListener(\"load\",function(){try{AwsWafCaptcha.renderCaptcha(document.getElementById(\"captcha\"),{apiKey:" + jsString(data.APIKey) + ",dynamicWidth:true,skipTitle:true,defaultLocale:\"ja-JP\",disableLanguageSelector:true,onSuccess:window.__harukiCaptcha.onSuccess,onError:window.__harukiCaptcha.onError});}catch(e){window.__harukiCaptcha.onError(e);}});\n" +
		"</script>\n"
	return []byte(page), nil
}

// jsString encodes s as a JSON/JS string literal (quotes included), safe to
// embed in a <script>.
func jsString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			b.WriteString("\\\"")
		case '\\':
			b.WriteString("\\\\")
		case '<':
			b.WriteString("\\u003c")
		case '>':
			b.WriteString("\\u003e")
		case '&':
			b.WriteString("\\u0026")
		case '\n':
			b.WriteString("\\n")
		case '\r':
			b.WriteString("\\r")
		case ' ':
			b.WriteString("\\u2028")
		case ' ':
			b.WriteString("\\u2029")
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// captchaRelayBase is the browser-facing prefix the page rewrites AWS WAF
// URLs to, e.g. /api/inherit/captcha/jp/awswaf/.
func captchaRelayBase(server harukiUtils.SupportedInheritUploadServer) string {
	return "/api/inherit/captcha/" + string(server) + "/" + captchaRelaySegment + "/"
}

func captchaTokenPath(server harukiUtils.SupportedInheritUploadServer) string {
	return "/api/inherit/captcha/" + string(server) + "/token"
}

// newCaptchaSession builds a standalone inherit session for the challenge
// page: it carries the game's signed cookies and the inherit egress, but
// drives no job.
func (s *inheritService) newCaptchaSession(server harukiUtils.SupportedInheritUploadServer) (*harukiSekai.InheritSession, error) {
	cfg, err := harukiSekai.NewInheritSessionConfig(s.deps.SekaiClient, s.deps.Proxy, server, s.deps.ServerCryptor, s.deps.InheritPacing, nil)
	if err != nil {
		return nil, err
	}
	return harukiSekai.NewInheritSession(cfg)
}

// handleCaptchaPage serves the rewritten AWS WAF challenge page for the owner
// to solve, fetched through the inherit egress with the game's signed cookies.
func (s *inheritService) handleCaptchaPage(c fiber.Ctx) error {
	server, err := harukiUtils.ParseSupportedInheritUploadServer(c.Params("server"))
	if err != nil {
		return respondProblem(c, errInvalidServer)
	}
	if !s.available() {
		return respondProblem(c, errVaultUnavailable)
	}
	ctx, cancel := context.WithTimeout(c.Context(), captchaRelayTimeout)
	defer cancel()
	sess, err := s.newCaptchaSession(server)
	if err != nil {
		return respondProblem(c, errInternal)
	}
	if err := sess.Bootstrap(ctx); err != nil {
		return respondProblem(c, errGameDegraded)
	}
	raw, _, err := sess.CaptchaPage(ctx)
	if err != nil {
		return respondProblem(c, errGameDegraded)
	}
	data, err := parseCaptchaPage(raw)
	if err != nil {
		return respondProblem(c, errGameDegraded)
	}
	page, err := renderCaptchaPage(data, captchaRelayBase(server), captchaTokenPath(server))
	if err != nil {
		return respondProblem(c, errGameDegraded)
	}
	c.Set("Content-Type", "text/html; charset=utf-8")
	c.Set("Cache-Control", "no-store")
	c.Set("Referrer-Policy", "no-referrer")
	return c.Status(fiber.StatusOK).Send(page)
}

// handleCaptchaRelay forwards one AWS WAF SDK request through the inherit
// egress so AWS sees the backend's IP. The upstream host comes from the path
// and is accepted only when it is an AWS WAF domain.
func (s *inheritService) handleCaptchaRelay(c fiber.Ctx) error {
	if _, err := harukiUtils.ParseSupportedInheritUploadServer(c.Params("server")); err != nil {
		return respondProblem(c, errInvalidServer)
	}
	rest := c.Params("*")
	host, path, _ := strings.Cut(rest, "/")
	if !awsWAFHostAllowed(host) {
		return respondProblem(c, errInvalidRequest)
	}
	upstream := "https://" + host + "/" + path
	if q := string(c.Request().URI().QueryString()); q != "" {
		upstream += "?" + q
	}
	headers := map[string]string{}
	for _, h := range []string{"User-Agent", "Accept", "Accept-Language", "Content-Type"} {
		if v := c.Get(h); v != "" {
			headers[h] = v
		}
	}
	ctx, cancel := context.WithTimeout(c.Context(), captchaRelayTimeout)
	defer cancel()
	client := harukiHttp.NewClient(s.deps.Proxy, captchaRelayTimeout)
	status, respHeaders, body, err := client.Request(ctx, c.Method(), upstream, headers, c.Body())
	if err != nil {
		return respondProblem(c, errGameDegraded)
	}
	if ct := respHeaders["Content-Type"]; ct != "" {
		c.Set("Content-Type", ct)
	}
	c.Set("Cache-Control", "no-store")
	return c.Status(status).Send(body)
}

type captchaTokenRequest struct {
	Token string `json:"token"`
}

// handleCaptchaToken caches a freshly solved AWS WAF token as the shared
// per-server token.
func (s *inheritService) handleCaptchaToken(c fiber.Ctx) error {
	meta, p := captureMeta(c)
	if p != nil {
		return respondProblem(c, p)
	}
	server, err := harukiUtils.ParseSupportedInheritUploadServer(c.Params("server"))
	if err != nil {
		return respondProblem(c, errInvalidServer)
	}
	if !s.available() {
		return respondProblem(c, errVaultUnavailable)
	}
	var req captchaTokenRequest
	if err := c.Bind().Body(&req); err != nil {
		return respondProblem(c, errInvalidRequest)
	}
	req.Token = strings.TrimSpace(req.Token)
	if req.Token == "" || len(req.Token) > captchaInputMaxLen {
		return respondProblem(c, errInvalidRequest)
	}
	ctx, cancel := context.WithTimeout(c.Context(), 2*time.Second)
	defer cancel()
	if err := s.storeWAFToken(ctx, server, req.Token); err != nil {
		return respondProblem(c, errStoreUnavailable)
	}
	s.writeAudit(meta, "inherit.captcha.token", "success", "", map[string]any{"server": string(server)})
	return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusOK, "ok", nil)
}
