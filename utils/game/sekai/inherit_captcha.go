package sekai

import (
	"context"
	"errors"
	"net/http"
	"strings"
)

// Project SEKAI JP (7.1.x) put its game API behind an AWS WAF CAPTCHA. A game
// call can answer 405 with the header x-amzn-waf-action: captcha, which the
// real client answers by having the player complete an AWS WAF CAPTCHA in a
// WebView and resending the call with the resulting token in x-aws-waf-token.
// AWS WAF issues the token to the client that solved the challenge and the
// client reuses it on later calls until it expires.
//
// A headless inherit cannot solve the challenge itself, so the session only:
//   - sends the token it was given (SetWAFToken) on every game API call, as
//     "none" when it has none, exactly as the client does;
//   - recognises the 405 captcha answer (ErrCaptchaRequired), so the job layer
//     can pause and have the owner complete the challenge;
//   - fetches the challenge page (CaptchaPage) through the same egress and
//     signed cookies the inherit uses, so it can be served to the owner.
const (
	// headerWAFToken is the request header the game reads the CAPTCHA token
	// from. The client sends it on every call to the API base, "none" when it
	// has no token.
	headerWAFToken = "x-aws-waf-token"
	// headerWAFAction is the response header AWS WAF sets to name the action
	// it took; "captcha" on the 405 that asks for a CAPTCHA.
	headerWAFAction = "X-Amzn-Waf-Action"

	wafActionCaptcha = "captcha"
	wafTokenNone     = "none"

	// captchaPagePath is the game's AWS WAF CAPTCHA challenge page, served at
	// the game API domain root (not under /api). The path is a fixed token in
	// the 7.1.x JP client; verify it against the client on a game update.
	captchaPagePath = "/5976531ca8df6f0921400589abb9abce"
)

// ErrCaptchaRequired marks a game answer of 405 with x-amzn-waf-action:
// captcha: the WAF wants a CAPTCHA solved before it will serve the call,
// because the token the session sends is missing, expired or rejected. A WAF
// 405 is refused before the game logic runs, so the call had no effect and is
// safe to repeat once a valid token is set - including the executing inherit
// call, which is otherwise never retried.
var ErrCaptchaRequired = errors.New("captcha required")

// IsCaptchaRequired reports whether err carries a 405 captcha challenge.
func IsCaptchaRequired(err error) bool {
	return errors.Is(err, ErrCaptchaRequired)
}

// SetWAFToken sets the AWS WAF token the session sends in x-aws-waf-token on
// every game API call. An empty token is sent as "none", like the client.
func (s *InheritSession) SetWAFToken(token string) { s.wafToken = token }

// wafTokenHeader is the x-aws-waf-token value to send: the set token, or
// "none" when none is set.
func (s *InheritSession) wafTokenHeader() string {
	if s.wafToken == "" {
		return wafTokenNone
	}
	return s.wafToken
}

// isCaptchaChallenge reports whether a game answer is the WAF's 405 captcha
// challenge.
func isCaptchaChallenge(status int, respHeaders map[string]string) bool {
	return status == http.StatusMethodNotAllowed &&
		strings.EqualFold(headerLookup(respHeaders, headerWAFAction), wafActionCaptcha)
}

// headerLookup reads a header value case-insensitively from a flattened
// header map (whose keys are canonical MIME keys).
func headerLookup(headers map[string]string, key string) string {
	if v, ok := headers[key]; ok {
		return v
	}
	for k, v := range headers {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

// captchaPageURL is the full URL of the WAF CAPTCHA challenge page for the
// session's region: the game API domain (s.api without its /api suffix), the
// fixed challenge path and the region's query.
func (s *InheritSession) captchaPageURL() string {
	return strings.TrimSuffix(s.api, "/api") + captchaPagePath + s.region.captchaQuery
}

// CaptchaPage fetches the game's AWS WAF CAPTCHA challenge page through the
// same egress and signed cookies the inherit uses, and returns its body and
// content type. The caller serves it to the account owner so the owner can
// complete the official challenge; the token the owner's solution yields is
// fed back to the session with SetWAFToken.
//
// The page itself is static CloudFront content, so fetching it server-side
// does not on its own route the AWS WAF SDK's challenge traffic through this
// egress; see the inherit captcha endpoint for how the challenge is served so
// the token AWS WAF issues is valid from this backend's IP.
func (s *InheritSession) CaptchaPage(ctx context.Context) (body []byte, contentType string, err error) {
	headers := map[string]string{}
	if cookie := s.headers["Cookie"]; cookie != "" {
		headers["Cookie"] = cookie
	}
	status, respHeaders, respBody, reqErr := s.http.Request(ctx, http.MethodGet, s.captchaPageURL(), headers, nil)
	if reqErr != nil {
		return nil, "", NewAPIError(s.redactText(captchaPagePath), http.MethodGet, 0, "request failed", s.redactError(reqErr))
	}
	if status != http.StatusOK {
		return nil, "", NewAPIError(s.redactText(captchaPagePath), http.MethodGet, status, "non-200 response", nil)
	}
	return respBody, headerLookup(respHeaders, "Content-Type"), nil
}
