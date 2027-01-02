package adminagent

import (
	"context"
	"errors"
	"math"
	"time"

	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"
)

// The reads of one administrator, over all of their tokens: a second token must
// not double what can be read.
const (
	readLimit       = 120
	readLimitWindow = time.Minute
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

type readLimiter struct {
	redis *harukiRedis.HarukiRedisManager
}

// take counts one read. retryAfter is not zero when it is one too many.
func (l *readLimiter) take(ctx context.Context, ownerID string) (remaining int, retryAfter time.Duration, err error) {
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
	retryAfter = readLimitWindow
	if left, err := l.redis.Redis.PTTL(ctx, key).Result(); err == nil && left > 0 {
		retryAfter = left
	}
	return 0, retryAfter, nil
}

// wholeSeconds rounds up, so that somebody who waits that long is let in.
func wholeSeconds(d time.Duration) int {
	return max(1, int(math.Ceil(d.Seconds())))
}
