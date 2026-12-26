// Package mailcode limits the wrong guesses at the six-digit codes that the
// backend mails to QQ addresses.
package mailcode

import (
	"context"
	"fmt"
	"time"

	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

const (
	// CodeSpace is the number of different codes.
	CodeSpace = 1_000_000

	// MissWindow is how long a wrong guess counts.
	MissWindow = 24 * time.Hour

	// A guess is right once in CodeSpace, whichever code it is meant for, and
	// each code only has a limit of its own. This one is for all codes of all
	// users: at most one of them may be guessed in a year (TestMissBudget).
	missLimit = 2500
	// The log warns when this part of missLimit is reached.
	missWarnPart = 3

	// More than typing errors come to. Without it a few users could use up what
	// everybody has together.
	userMissLimit = 20

	// KEYS are the counters, ARGV their limits, the window and whether the guess
	// is wrong. It answers which counter is full, and the misses of all users
	// after a wrong guess that was counted.
	countGuessScript = `
for i = 1, #KEYS do
  if tonumber(redis.call('GET', KEYS[i]) or '0') >= tonumber(ARGV[i]) then return {i, 0} end
end
if ARGV[#KEYS + 2] ~= '1' then return {0, 0} end
for i = 1, #KEYS do
  if redis.call('INCR', KEYS[i]) == 1 then redis.call('PEXPIRE', KEYS[i], ARGV[#KEYS + 1]) end
end
return {0, tonumber(redis.call('GET', KEYS[1]))}
`
)

// CountGuess admits a guess at a mailed code and counts it if it is wrong. It
// returns the counter that is full, which refuses the guess whether it is right
// or not: the caller then says neither, and leaves the code as it is.
func CountGuess(ctx context.Context, manager *harukiRedis.HarukiRedisManager, userID string, right bool) (full string, err error) {
	wrong := 1
	if right {
		wrong = 0
	}
	keys := []string{manager.KeyBuilder().BuildMailCodeMissKey(), manager.KeyBuilder().BuildMailCodeMissUserKey(userID)}
	result, err := manager.Redis.Eval(ctx, countGuessScript, keys, missLimit, userMissLimit, MissWindow.Milliseconds(), wrong).Int64Slice()
	if err != nil {
		return "", fmt.Errorf("count a guess at a mailed code: %w", err)
	}
	if len(result) != 2 || result[0] < 0 || result[0] > int64(len(keys)) {
		return "", fmt.Errorf("count a guess at a mailed code: unexpected result %v", result)
	}
	if result[0] > 0 {
		return keys[result[0]-1], nil
	}
	switch result[1] {
	case missLimit / missWarnPart:
		harukiLogger.Warnf("Many wrong guesses at mailed codes: %d of the %d that all users have in %s, the last one by user %s", result[1], missLimit, MissWindow, userID)
	case missLimit:
		harukiLogger.Errorf("Mailed codes are refused until the %s window ends: all users together had %d wrong guesses, the last one by user %s", MissWindow, missLimit, userID)
	}
	return "", nil
}
