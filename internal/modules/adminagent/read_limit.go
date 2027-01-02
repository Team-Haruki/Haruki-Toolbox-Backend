package adminagent

import (
	"context"
	"errors"
	"math"
	"time"

	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"
)

// The calls of one administrator, over all of their tokens: a second token must
// not double what can be read or proposed.
const (
	readLimit       = 120
	readLimitWindow = time.Minute

	requestLimit       = 20
	requestLimitWindow = 24 * time.Hour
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

func (l *limiter) takeRead(ctx context.Context, ownerID string) (remaining int, retryAfter time.Duration, err error) {
	return l.take(ctx, l.redis.KeyBuilder().BuildAdminAgentReadKey(ownerID), readLimit, readLimitWindow)
}

func (l *limiter) takeRequest(ctx context.Context, ownerID string) (retryAfter time.Duration, err error) {
	_, retryAfter, err = l.take(ctx, l.redis.KeyBuilder().BuildAdminAgentRequestKey(ownerID), requestLimit, requestLimitWindow)
	return retryAfter, err
}

// take counts one call. retryAfter is not zero when it is one too many.
func (l *limiter) take(ctx context.Context, key string, limit int, window time.Duration) (remaining int, retryAfter time.Duration, err error) {
	if l.redis == nil || l.redis.Redis == nil {
		return 0, 0, errNoCounter
	}
	count, err := l.redis.IncrementWithTTL(ctx, key, window)
	if err != nil {
		return 0, 0, err
	}
	if count <= int64(limit) {
		return limit - int(count), 0, nil
	}
	retryAfter = window
	if left, err := l.redis.Redis.PTTL(ctx, key).Result(); err == nil && left > 0 {
		retryAfter = left
	}
	return 0, retryAfter, nil
}

// wholeSeconds rounds up, so that somebody who waits that long is let in.
func wholeSeconds(d time.Duration) int {
	return max(1, int(math.Ceil(d.Seconds())))
}
