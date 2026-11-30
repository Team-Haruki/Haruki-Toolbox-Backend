package sekai

import (
	"context"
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

func TestCaptchaPageFetchedThroughSessionEgress(t *testing.T) {
	g, srv := newFakeGame(t)
	s := newTestSession(t, ServerJP, srv.URL, nil)
	s.headers["Cookie"] = "CloudFront-Policy=p; CloudFront-Signature=sig"

	const html = "<!doctype html><div id=\"captcha\"></div>"
	var gotCookie, gotLang string
	g.override["/5976531ca8df6f0921400589abb9abce"] = func(w http.ResponseWriter, r *http.Request) {
		gotCookie = r.Header.Get("Cookie")
		gotLang = r.URL.Query().Get("lang")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(html))
	}

	body, ct, err := s.CaptchaPage(context.Background())
	if err != nil {
		t.Fatalf("CaptchaPage: %v", err)
	}
	if string(body) != html {
		t.Fatalf("body = %q, want %q", string(body), html)
	}
	if ct != "text/html; charset=utf-8" {
		t.Fatalf("content type = %q", ct)
	}
	if gotCookie != "CloudFront-Policy=p; CloudFront-Signature=sig" {
		t.Fatalf("signed cookies were not forwarded: %q", gotCookie)
	}
	if gotLang != "ja-JP" {
		t.Fatalf("JP captcha page lang = %q, want ja-JP", gotLang)
	}
}

func TestCaptchaPageNon200IsError(t *testing.T) {
	g, srv := newFakeGame(t)
	s := newTestSession(t, ServerJP, srv.URL, nil)
	g.override["/5976531ca8df6f0921400589abb9abce"] = func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	}

	if _, _, err := s.CaptchaPage(context.Background()); err == nil || APIStatus(err) != http.StatusForbidden {
		t.Fatalf("CaptchaPage on 403 = %v (status %d), want a 403 APIError", err, APIStatus(err))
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
