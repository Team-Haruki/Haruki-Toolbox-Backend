package adminagent

import (
	"context"
	"errors"
	"math"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"
)

// The reads of one administrator, over all of their tokens: a second token must
// not double what can be read.
const (
	readLimit       = 120
	readLimitWindow = time.Minute
)

// The replies of one administrator, over all of their tokens.
const (
	repliesPerHour = 60
	repliesPerDay  = 150
)

// A program sends its calls all at once, and some of them read for seconds. The
// database has to stay free for everybody else.
const (
	runningReads         = 4
	runningReadsPerOwner = 2
	readPatience         = 10 * time.Second
)

func newReadPlaces() *fairslots.Gate { return fairslots.New(runningReads, 2*readLimit) }

var errNoCounter = errors.New("redis is not configured")

type limiter struct {
	redis *harukiRedis.HarukiRedisManager
}

// take counts one read. retryAfter is not zero when it is one too many.
func (l *limiter) take(ctx context.Context, ownerID string) (remaining int, retryAfter time.Duration, err error) {
	if l.redis == nil || l.redis.Redis == nil {
		return 0, 0, errNoCounter
	}
	key := l.redis.KeyBuilder().BuildAdminAgentReadKey(ownerID)
	count, err := l.redis.IncrementWithTTL(ctx, key, readLimitWindow)
	if err != nil {
		return 0, 0, err
	}
	if count <= readLimit {
		return readLimit - int(count), 0, nil
	}
	return 0, l.timeLeft(ctx, key, readLimitWindow), nil
}

// timeLeft is when the window of a counter ends, or the whole window when nobody
// can tell.
func (l *limiter) timeLeft(ctx context.Context, key string, window time.Duration) time.Duration {
	if left, err := l.redis.Redis.PTTL(ctx, key).Result(); err == nil && left > 0 {
		return left
	}
	return window
}

func (l *limiter) replyCounters(ownerID string) []harukiRedis.Counter {
	keys := l.redis.KeyBuilder()
	return []harukiRedis.Counter{ // the one to wait longer for comes first
		{Key: keys.BuildAdminAgentReplyKey("day", ownerID), Limit: repliesPerDay, Window: 24 * time.Hour},
		{Key: keys.BuildAdminAgentReplyKey("hour", ownerID), Limit: repliesPerHour, Window: time.Hour},
	}
}

// takeReplies counts replies that are about to be sent. retryAfter is not zero
// when they are too many, and then none of them is counted.
func (l *limiter) takeReplies(ctx context.Context, ownerID string, amount int) (retryAfter time.Duration, err error) {
	counters := l.replyCounters(ownerID)
	limited, _, err := l.redis.TakeFromAll(ctx, amount, counters...)
	if err != nil || limited < 0 {
		return 0, err
	}
	return l.timeLeft(ctx, counters[limited].Key, counters[limited].Window), nil
}

// giveBackReplies is for replies that were counted and not sent. Losing them only
// costs allowance.
func (l *limiter) giveBackReplies(ctx context.Context, ownerID string, amount int) {
	ctx, cancel := harukiAPIHelper.CleanupContext(ctx)
	defer cancel()
	for _, counter := range l.replyCounters(ownerID) {
		for range amount {
			_ = l.redis.GiveBack(ctx, counter.Key)
		}
	}
}

// wholeSeconds rounds up, so that somebody who waits that long is let in.
func wholeSeconds(d time.Duration) int {
	return max(1, int(math.Ceil(d.Seconds())))
}
