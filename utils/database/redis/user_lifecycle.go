package redis

import (
	"context"
	"time"
)

// InheritActiveKeyPrefix is shared by transfer-job admission and permanent
// account deletion so an account cannot disappear while a transfer is running.
const InheritActiveKeyPrefix = "inherit:jobs:active:"

// AccountDeletionLockPrefix cannot collide with the UUIDs used as job IDs.
const AccountDeletionLockPrefix = "account-deletion:"

// gameDataDeletedTTL is longer than any upload runs. The longest is that of a
// transfer job, which ends with its record after an hour.
const gameDataDeletedTTL = time.Hour

// MarkGameDataDeleted records that the stored data of a game account was deleted
// on request, for uploads that were already running.
func (r *HarukiRedisManager) MarkGameDataDeleted(ctx context.Context, server string, gameUserID int64) error {
	return r.Redis.Set(ctx, BuildGameDataDeletedKey(server, gameUserID), "1", gameDataDeletedTTL).Err()
}

// GameDataDeletedLately reports whether MarkGameDataDeleted was called for the
// game account while an upload that runs now may already have been running.
func (r *HarukiRedisManager) GameDataDeletedLately(ctx context.Context, server string, gameUserID int64) (bool, error) {
	if r == nil || r.Redis == nil {
		return false, nil // no deletion runs without Redis
	}
	n, err := r.Redis.Exists(ctx, BuildGameDataDeletedKey(server, gameUserID)).Result()
	return n != 0, err
}
