package main

import (
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestDeliverCaptchaResultRetriesUntilAcknowledged(t *testing.T) {
	ack := make(chan struct{}, 1)
	var sent []message
	err := deliverCaptchaResult(func(m message) error {
		sent = append(sent, m)
		if len(sent) == 2 {
			ack <- struct{}{}
		}
		return nil
	}, "test-result", time.Now().Add(45*time.Second), ack, make(chan struct{}), time.Millisecond)
	if err != nil || len(sent) != 2 {
		t.Fatalf("delivery returned %v after %d sends", err, len(sent))
	}
	if sent[1].Type != "token" || sent[1].Data != sent[0].Data || sent[1].TTLSeconds > sent[0].TTLSeconds {
		t.Fatal("retry sent a different result or extended its expiry")
	}
}

func TestDeliverCaptchaResultStopsOnTimeoutAndWriteFailure(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		sends int
	}{
		{name: "no acknowledgement", sends: captchaResultSendLimit},
		{name: "connection unusable", err: errors.New("write failed"), sends: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sends := 0
			err := deliverCaptchaResult(func(message) error {
				sends++
				return tc.err
			}, "test-result", time.Now().Add(45*time.Second), make(chan struct{}), make(chan struct{}), time.Millisecond)
			if err == nil || sends != tc.sends {
				t.Fatalf("delivery returned %v after %d sends, wanted %d sends", err, sends, tc.sends)
			}
		})
	}
}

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
		"10.1.2.3:9":                true,
		"192.0.2.11:51234":          false,
		"10.2.0.1:9":                false,
		"not-an-address":            false,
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

func TestLastSolve(t *testing.T) {
	var solved lastSolve
	if left := solved.left(); left != 0 {
		t.Fatalf("nothing solved yet, left = %s", left)
	}
	solved.set(time.Minute)
	if left := solved.left(); left <= 50*time.Second {
		t.Fatalf("left = %s", left)
	}
	solved.set(-time.Second)
	if left := solved.left(); left != 0 {
		t.Fatalf("an expired solve still counts, left = %s", left)
	}
}

func TestSolveTrackerIgnoresWhatThePageHoldsBeforeAClick(t *testing.T) {
	// The page refreshes a leftover token by itself right after it loads; that
	// token still passes the WAF for a few seconds but nobody solved anything.
	tracker := solveTracker{seen: "leftover"}
	for _, token := range []string{"", "leftover", "refreshed", "refreshed-again"} {
		if tracker.candidate(token, false) || tracker.candidate(token, true) {
			t.Fatalf("%q is a candidate before any click", token)
		}
	}

	tracker.clicked = true
	if tracker.candidate("refreshed-again", true) {
		t.Fatal("the token held at the first click is not a solve")
	}
	// A token that changed after a click, with the widget's success: ask at once.
	if !tracker.candidate("solved", true) {
		t.Fatal("a solved token is not probed")
	}
	tracker.answered("solved")
	if tracker.candidate("solved", true) {
		t.Fatal("an answered token is probed again")
	}
}

func TestSolveTrackerWaitsForTheWidgetSignal(t *testing.T) {
	tracker := solveTracker{seen: "before", clicked: true}
	// Changed, but the widget has not said "solved" yet: held back, then asked anyway.
	for poll := 1; poll < solveGrace; poll++ {
		if tracker.candidate("changed", false) {
			t.Fatalf("probed on poll %d without the success signal", poll)
		}
	}
	if !tracker.candidate("changed", false) {
		t.Fatal("never probed without the success signal")
	}
	tracker.answered("changed")
	// The signal arriving within the grace is taken at once.
	if tracker.candidate("next", false) || !tracker.candidate("next", true) {
		t.Fatal("the success signal within the grace must start the probe")
	}
}
