package sekai

import (
	"context"
	"io"
	"net/http"
	"testing"
)

// captureHeader overrides a path on the fake game to record one request header
// and answer 200 with an empty body.
func (g *fakeGame) captureHeader(path, header string, into *string) {
	g.override[path] = func(w http.ResponseWriter, r *http.Request) {
		*into = r.Header.Get(header)
	}
}

func TestWAFTokenHeaderSentOnEveryCall(t *testing.T) {
	g, srv := newFakeGame(t)
	s := newTestSession(t, ServerJP, srv.URL, nil)

	var got string
	g.captureHeader("/api/ping", headerWAFToken, &got)

	if _, _, err := s.call(context.Background(), "GET", "/ping", nil, nil); err != nil {
		t.Fatalf("call: %v", err)
	}
	if got != wafTokenNone {
		t.Fatalf("x-aws-waf-token without a token = %q, want %q", got, wafTokenNone)
	}

	s.SetWAFToken("tok-123")
	if _, _, err := s.call(context.Background(), "GET", "/ping", nil, nil); err != nil {
		t.Fatalf("call: %v", err)
	}
	if got != "tok-123" {
		t.Fatalf("x-aws-waf-token with a token = %q, want %q", got, "tok-123")
	}
}

func TestCaptchaChallengeDetected(t *testing.T) {
	g, srv := newFakeGame(t)
	s := newTestSession(t, ServerJP, srv.URL, nil)
	g.override["/api/ping"] = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-amzn-waf-action", "captcha")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}

	_, status, err := s.call(context.Background(), "GET", "/ping", nil, nil)
	if status != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", status)
	}
	if !IsCaptchaRequired(err) {
		t.Fatalf("IsCaptchaRequired(%v) = false, want true", err)
	}
	if APIStatus(err) != http.StatusMethodNotAllowed {
		t.Fatalf("APIStatus = %d, want 405", APIStatus(err))
	}
	if IsUpgradeRequired(err) {
		t.Fatalf("a captcha 405 must not read as a 426 upgrade")
	}
}

func TestCaptcha405WithoutActionIsNotCaptcha(t *testing.T) {
	g, srv := newFakeGame(t)
	s := newTestSession(t, ServerJP, srv.URL, nil)
	g.override["/api/ping"] = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusMethodNotAllowed)
	}

	_, status, err := s.call(context.Background(), "GET", "/ping", nil, nil)
	if status != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", status)
	}
	if IsCaptchaRequired(err) {
		t.Fatalf("a 405 without x-amzn-waf-action must not be a captcha challenge")
	}
	if !IsAPIError(err) {
		t.Fatalf("expected a plain APIError, got %v", err)
	}
}

func TestWAFActionVerifyIsNotCaptcha(t *testing.T) {
	g, srv := newFakeGame(t)
	s := newTestSession(t, ServerJP, srv.URL, nil)
	g.override["/api/ping"] = func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("x-amzn-waf-action", "verify")
		w.WriteHeader(http.StatusMethodNotAllowed)
	}

	_, _, err := s.call(context.Background(), "GET", "/ping", nil, nil)
	if IsCaptchaRequired(err) {
		t.Fatalf("x-amzn-waf-action: verify must not be treated as captcha")
	}
}

func TestWAFTokenHeaderValue(t *testing.T) {
	s := &InheritSession{}
	if got := s.wafTokenHeader(); got != wafTokenNone {
		t.Fatalf("empty token header = %q, want %q", got, wafTokenNone)
	}
	s.SetWAFToken("abc")
	if got := s.wafTokenHeader(); got != "abc" {
		t.Fatalf("token header = %q, want abc", got)
	}
}

func TestOnlyJPInheritIsCaptchaGated(t *testing.T) {
	if !InheritCaptchaGated(ServerJP) {
		t.Fatal("JP inherit calls are gated by the WAF CAPTCHA")
	}
	if InheritCaptchaGated(ServerEN) || InheritCaptchaGated("kr") {
		t.Fatal("only JP is gated")
	}
}

func TestProbeWAFToken(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   int
		action   string
		accepted bool
		wantErr  bool
	}{
		{"waf rejected", http.StatusMethodNotAllowed, "captcha", false, false},
		{"game reached", http.StatusNotFound, "", true, false},
		{"inconclusive", http.StatusForbidden, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g, srv := newFakeGame(t)
			s := newTestSession(t, ServerJP, srv.URL, nil)
			s.SetWAFToken("probe-token")
			g.override["/api/inherit/user/PROBEONLY00000001"] = func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				if r.Header.Get(headerWAFToken) != "probe-token" || len(body) != 16 || r.URL.Query().Get("isExecuteInherit") != "False" {
					t.Errorf("invalid probe request")
				}
				if tc.action != "" {
					w.Header().Set(headerWAFAction, tc.action)
				}
				w.WriteHeader(tc.status)
			}
			accepted, err := s.ProbeWAFToken(context.Background())
			if accepted != tc.accepted || (err != nil) != tc.wantErr {
				t.Fatalf("ProbeWAFToken = %t, %v", accepted, err)
			}
		})
	}
}
