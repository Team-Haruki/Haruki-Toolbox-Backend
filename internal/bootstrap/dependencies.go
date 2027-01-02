package bootstrap

import (
	"context"
	"fmt"
	"time"

	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	goredis "github.com/redis/go-redis/v9"
)

const startupDependencyTimeout = 15 * time.Second

// redisLoadingTimeout is how long the start waits for a Redis that answers but
// still reads its data from disk, as it does after a restart of the machine.
// Ending the process would only have it started over and over meanwhile.
const redisLoadingTimeout = 2 * time.Minute

var redisLoadingPoll = time.Second

func ensureRedisReady(ctx context.Context, redisManager *harukiRedis.HarukiRedisManager) error {
	if redisManager == nil || redisManager.Redis == nil {
		return fmt.Errorf("redis client is not initialized")
	}
	ping := func() error {
		pingCtx, cancel := context.WithTimeout(ctx, startupDependencyTimeout)
		defer cancel()
		return redisManager.Redis.Ping(pingCtx).Err()
	}
	err := ping()
	if goredis.HasErrorPrefix(err, "LOADING") {
		harukiLogger.Infof("Redis is loading its data, waiting for up to %s", redisLoadingTimeout)
	}
	for goredis.HasErrorPrefix(err, "LOADING") {
		select {
		case <-ctx.Done():
			return fmt.Errorf("redis ping failed: %w", err)
		case <-time.After(redisLoadingPoll):
			err = ping()
		}
	}
	if err != nil {
		return fmt.Errorf("redis ping failed: %w", err)
	}
	return nil
}

func startupContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), startupDependencyTimeout)
}
