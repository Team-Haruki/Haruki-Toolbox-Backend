package mailcode

import (
	"fmt"
	"testing"
	"time"

	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"
)

// Every guess is right once in CodeSpace, so the expected number of codes
// guessed in a year is the number of guesses in a year divided by it.
func TestMissBudget(t *testing.T) {
	const windowsPerYear = float64(365*24*time.Hour) / float64(MissWindow)
	if hits := windowsPerYear * missLimit / CodeSpace; hits > 1 {
		t.Fatalf("the limits allow %.2f guessed codes a year, more than one", hits)
	}
	if missLimit/userMissLimit < 100 {
		t.Fatalf("%d users can use up what all have", missLimit/userMissLimit)
	}
}

func TestCountGuess(t *testing.T) {
	server := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	manager := &harukiRedis.HarukiRedisManager{Redis: client}
	keys := manager.KeyBuilder()
	guess := func(user string, right bool, full string) {
		t.Helper()
		got, err := CountGuess(t.Context(), manager, user, right)
		if err != nil || got != full {
			t.Fatalf("guess of %s (right: %v): full %q, %v; want %q", user, right, got, err, full)
		}
	}

	for range userMissLimit {
		guess("first", true, "")
		guess("first", false, "")
	}
	guess("first", false, keys.BuildMailCodeMissUserKey("first"))
	guess("first", true, keys.BuildMailCodeMissUserKey("first"))
	for miss := userMissLimit; miss < missLimit; miss++ {
		guess(fmt.Sprint("user-", miss/userMissLimit), false, "")
	}
	// All users together are at the limit: it applies to who has not failed yet.
	guess("last", false, keys.BuildMailCodeMissKey())
	guess("last", true, keys.BuildMailCodeMissKey())
	if misses, err := server.Get(keys.BuildMailCodeMissKey()); err != nil || misses != fmt.Sprint(missLimit) {
		t.Fatalf("misses = %s, %v", misses, err)
	}

	server.FastForward(MissWindow)
	guess("first", false, "")
	guess("last", true, "")
}

func TestCountGuessNeedsRedis(t *testing.T) {
	server := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: server.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	server.SetError("fixture")
	if _, err := CountGuess(t.Context(), &harukiRedis.HarukiRedisManager{Redis: client}, "user", true); err == nil {
		t.Fatal("a guess was admitted without its counters")
	}
}
