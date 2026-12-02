package sekai

import (
	"context"
	"errors"
	"net/http"
	"strings"

	harukiUtils "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"
)

// Project SEKAI JP (7.1.x) put its game API behind an AWS WAF CAPTCHA. A game
// call can answer 405 with the header x-amzn-waf-action: captcha, which the
// real client answers by having the player complete an AWS WAF CAPTCHA in a
// WebView and resending the call with the resulting token in x-aws-waf-token.
// AWS WAF issues the token to the client that solved the challenge and the
// client reuses it on later calls until it expires.
//
// An inherit session cannot solve the challenge itself, so it only:
//   - sends the token it was given (SetWAFToken) on every game API call, as
//     "none" when it has none, exactly as the client does;
//   - recognises the 405 captcha answer (ErrCaptchaRequired), so the job layer
//     can tell it from the game's own 405.
//
// The job layer gets a token from the automatic solver or the human
// inherit-captcha service and hands it to the session.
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

// InheritCaptchaGated reports whether server's inherit endpoints sit behind the
// AWS WAF CAPTCHA, so the checking and the executing inherit call need a
// solved token. Only those two calls are gated: the login, the new-code and
// the data calls that follow are served without one.
func InheritCaptchaGated(server harukiUtils.SupportedInheritUploadServer) bool {
	return inheritRegions[server].wafCaptcha
}

// SetWAFToken sets the AWS WAF token the session sends in x-aws-waf-token on
// every game API call. An empty token is sent as "none", like the client.
func (s *InheritSession) SetWAFToken(token string) { s.wafToken = token }

// ProbeWAFToken checks a freshly solved token against the same game egress
// used by the inherit call. The made-up code and opaque body cannot transfer
// an account. The WAF's 405 means the token was rejected; a game-side 4xx
// (other than 403) means it reached the game and is usable.
func (s *InheritSession) ProbeWAFToken(ctx context.Context) (bool, error) {
	const path = "/inherit/user/PROBEONLY00000001?isExecuteInherit=False"
	probeBody := []byte{255, 163, 189, 98, 20, 243, 63, 231, 60, 183, 47, 238, 34, 98, 190, 219}
	_, status, err := s.call(ctx, http.MethodPost, path, probeBody, nil)
	if IsCaptchaRequired(err) {
		return false, nil
	}
	if status == 0 || status == http.StatusForbidden || status == http.StatusTooManyRequests || status >= 500 {
		return false, errors.New("WAF token probe was inconclusive")
	}
	return true, nil
}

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
