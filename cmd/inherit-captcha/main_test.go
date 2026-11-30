package main

import (
	"net/http"
	"testing"
	"time"
)

func TestCookiePairs(t *testing.T) {
	// The signature endpoint packs the three cookies into one header line.
	pairs := cookiePairs([]string{
		"CloudFront-Policy=pol; Path=/; Secure, CloudFront-Signature=sig; Path=/; Secure, CloudFront-Key-Pair-Id=kid; Path=/",
		"other=1; Path=/",
	})
	if pairs["CloudFront-Policy"] != "pol" || pairs["CloudFront-Signature"] != "sig" || pairs["CloudFront-Key-Pair-Id"] != "kid" || len(pairs) != 3 {
		t.Fatalf("pairs = %v", pairs)
	}
	if got := cookieHeader(pairs); got != "CloudFront-Policy=pol; CloudFront-Signature=sig; CloudFront-Key-Pair-Id=kid" {
		t.Fatalf("header = %q", got)
	}
}

func TestAllowFrom(t *testing.T) {
	allow, err := parseAllowFrom("192.0.2.10, 10.1.0.0/16")
	if err != nil {
		t.Fatal(err)
	}
	cfg := config{allowFrom: allow}
	for addr, want := range map[string]bool{
		"192.0.2.10:51234":          true,
		"[::ffff:192.0.2.10]:51234": true,
		"10.1.2.3:9":                   true,
		"192.0.2.11:51234":          false,
		"10.2.0.1:9":                   false,
		"not-an-address":               false,
	} {
		if got := cfg.allowed(addr); got != want {
			t.Errorf("allowed(%s) = %v, want %v", addr, got, want)
		}
	}
	if !(config{}).allowed("203.0.113.9:1") {
		t.Error("an empty list allows everyone")
	}
	if _, err := parseAllowFrom("not-an-address"); err == nil {
		t.Error("a bad entry must be refused")
	}
}

func TestWAFVerdict(t *testing.T) {
	for _, tc := range []struct {
		status            int
		action            string
		accepted, decided bool
	}{
		{http.StatusMethodNotAllowed, "captcha", false, true}, // the WAF still wants a solve
		{http.StatusNotFound, "", true, true},                 // through the WAF; no such code
		{http.StatusBadRequest, "", true, true},
		{http.StatusMethodNotAllowed, "", true, true}, // the game's own 405, past the WAF
		{http.StatusForbidden, "", false, false},      // CloudFront refused the cookies
		{http.StatusTooManyRequests, "", false, false},
		{http.StatusServiceUnavailable, "", false, false},
	} {
		accepted, decided := wafVerdict(tc.status, tc.action)
		if accepted != tc.accepted || decided != tc.decided {
			t.Errorf("wafVerdict(%d, %q) = %v, %v", tc.status, tc.action, accepted, decided)
		}
	}
}

func TestTokenCache(t *testing.T) {
	var cache tokenCache
	if tok, left := cache.get(); tok != "" || left != 0 {
		t.Fatalf("empty cache = %q, %s", tok, left)
	}
	cache.set("tok", time.Minute)
	if tok, left := cache.get(); tok != "tok" || left <= 50*time.Second {
		t.Fatalf("cache = %q, %s", tok, left)
	}
	cache.set("tok", -time.Second)
	if tok, _ := cache.get(); tok != "" {
		t.Fatal("an expired token is still handed out")
	}
}
