package connections

import (
	"errors"
	"strings"
	"testing"
	"time"

	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

func newRequests(t *testing.T) (Requests, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	requests, err := NewRequests(&harukiRedis.HarukiRedisManager{Redis: client})
	if err != nil {
		t.Fatal(err)
	}
	return requests, server
}

func issue(t *testing.T, r Requests, userID string) string {
	t.Helper()
	shown, _, err := r.Issue(t.Context(), userID, now)
	if err != nil {
		t.Fatal(err)
	}
	code, ok := NormalizeCode(strings.ToLower(" " + shown + " "))
	if !ok || len(shown) != 9 {
		t.Fatalf("the code %q is not accepted", shown)
	}
	return code
}

func state(t *testing.T, r Requests, userID string) Request {
	t.Helper()
	request, err := r.Current(t.Context(), userID, now)
	if err != nil {
		t.Fatal(err)
	}
	return request
}

func TestRequestIsClaimedByOneIdentity(t *testing.T) {
	r, server := newRequests(t)
	ctx := t.Context()
	code := issue(t, r, alice)
	if got := state(t, r, alice); got.State != RequestIssued || got.NumberMatches("") {
		t.Fatalf("%+v", got)
	}
	if number, _, err := r.Claimed(ctx, code, bot); err != nil || number != "" {
		t.Fatalf("before the claim: %q %v", number, err)
	}
	number, left, err := r.Claim(ctx, code, linkCode(), true)
	if err != nil || len(number) != 4 || left <= 0 || left > RequestTTL {
		t.Fatalf("%q %s %v", number, left, err)
	}
	// The bot may ask again, after a timeout for example.
	if again, _, err := r.Claim(ctx, code, linkCode(), true); err != nil || again != number {
		t.Errorf("claimed again: %q %v", again, err)
	}
	if again, _, err := r.Claimed(ctx, code, bot); err != nil || again != number {
		t.Errorf("asked again: %q %v", again, err)
	}
	got := state(t, r, alice)
	if got.State != RequestClaimed || got.Subject != linkCode() || !got.InGroup || !got.NumberMatches(" "+number) || got.NumberMatches("x") {
		t.Errorf("%+v", got)
	}
	for _, key := range server.Keys() {
		if strings.Contains(key, code) || strings.Contains(key, bot.PlatformUserID) {
			t.Errorf("the key %s says too much", key)
		}
	}

	thief := linkCode()
	thief.PlatformUserID = "somebody-else"
	if n, _, err := r.Claimed(ctx, code, thief.Identity); err != nil || n != "" {
		t.Errorf("another identity was told %q %v", n, err)
	}
	for range 2 {
		if _, _, err := r.Claim(ctx, code, thief, false); !errors.Is(err, ErrCodeUsed) {
			t.Errorf("a second identity: %v", err)
		}
	}
	if got := state(t, r, alice); got.State != RequestCancelled || got.CancelReason != CancelledCodeReused || got.NumberMatches(number) {
		t.Errorf("the request goes on: %+v", got)
	}
	if _, _, err := r.Claim(ctx, code, linkCode(), false); !errors.Is(err, ErrCodeUsed) {
		t.Errorf("the first identity after that: %v", err)
	}
}

func TestRequestEnds(t *testing.T) {
	r, server := newRequests(t)
	ctx := t.Context()
	first := issue(t, r, alice)
	second := issue(t, r, alice)
	other := issue(t, r, bob)
	if _, _, err := r.Claim(ctx, first, linkCode(), false); !errors.Is(err, ErrCodeInvalid) {
		t.Errorf("a replaced code: %v", err)
	}
	if _, _, err := r.Claim(ctx, second, linkCode(), false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{2, 1, 0, 0} {
		if left, err := r.WrongNumber(ctx, alice); err != nil || left != want {
			t.Errorf("%d tries left (%v), want %d", left, err, want)
		}
	}
	if _, _, err := r.Claim(ctx, second, linkCode(), false); !errors.Is(err, ErrCodeUsed) {
		t.Errorf("claimed again after three wrong numbers: %v", err)
	}
	if got := state(t, r, alice); got.State != RequestCancelled || got.CancelReason != CancelledWrongNumber {
		t.Errorf("after three wrong numbers: %+v", got)
	}
	if left, _ := r.WrongNumber(ctx, bob); left != 0 || state(t, r, bob).State != RequestIssued {
		t.Error("a number for a code that nobody has sent")
	}
	if err := r.End(ctx, bob, Request{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := r.Claim(ctx, other, linkCode(), false); !errors.Is(err, ErrCodeInvalid) {
		t.Errorf("a cancelled code: %v", err)
	}
	last := issue(t, r, alice)
	server.FastForward(RequestTTL + time.Second)
	if _, _, err := r.Claim(ctx, last, linkCode(), false); !errors.Is(err, ErrCodeInvalid) {
		t.Errorf("an expired code: %v", err)
	}
	if keys := server.Keys(); len(keys) != 0 {
		t.Errorf("left in Redis: %v", keys)
	}
}

// Somebody who has asked for the next code in another tab keeps it when the
// first request is done.
func TestEndLeavesALaterRequest(t *testing.T) {
	r, _ := newRequests(t)
	issue(t, r, alice)
	first := state(t, r, alice)
	code := issue(t, r, alice)
	if err := r.End(t.Context(), alice, first); err != nil || state(t, r, alice).State != RequestIssued {
		t.Errorf("the later request has gone: %v", err)
	}
	if _, _, err := r.Claim(t.Context(), code, linkCode(), false); err != nil {
		t.Errorf("its code: %v", err)
	}
	if err := r.End(t.Context(), alice, state(t, r, alice)); err != nil || state(t, r, alice).State != RequestNone {
		t.Errorf("the request itself is still there: %v", err)
	}
}

func TestNormalizeCode(t *testing.T) {
	for raw, want := range map[string]string{
		"BCDF-GHJK": "BCDFGHJK", "bcdf ghjk": "BCDFGHJK", "BCDF–GHJK": "BCDFGHJK", "BCDF　GHJK": "BCDFGHJK",
		"BCDFGHJ": "", "BCDFGHJKL": "", "ACDFGHJK": "", "": "", strings.Repeat("-", 60) + "BCDFGHJK": "",
	} {
		if got, ok := NormalizeCode(raw); got != want || ok != (want != "") {
			t.Errorf("%q: %q %v", raw, got, ok)
		}
	}
}
