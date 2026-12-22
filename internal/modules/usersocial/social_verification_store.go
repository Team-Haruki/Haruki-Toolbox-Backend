package usersocial

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	goredis "github.com/redis/go-redis/v9"
)

const (
	socialPlatformVerifyTTL         = 5 * time.Minute
	socialPlatformVerifyMaxAttempts = 5
	socialVerificationPendingPrefix = "pending:"
	// socialVerificationMaxOwners bounds the challenges that a submitted code
	// is compared with. Past it, the oldest one of the account gives way.
	socialVerificationMaxOwners = 64
)

var errUnreadableSocialChallenge = errors.New("unreadable social verification challenge")

// The status token also identifies the issuance generation. Verification
// reserves exactly this record before writing any account binding.
type socialVerificationChallenge struct {
	CodeDigest  string `json:"digest"`
	OwnerID     string `json:"owner"`
	StatusToken string `json:"statusToken"`
}

// storedSocialChallenge is a challenge with the place it was read from.
type storedSocialChallenge struct {
	socialVerificationChallenge
	key     string
	encoded string
}

func encodeSocialVerificationChallenge(keys harukiRedis.KeyBuilder, code, ownerID, statusToken string) (string, error) {
	record, err := jsoncodec.Marshal(socialVerificationChallenge{
		CodeDigest:  keys.SocialVerificationCodeDigest(statusToken, code),
		OwnerID:     ownerID,
		StatusToken: statusToken,
	})
	return string(record), err
}

// addSocialChallengeOwner makes the challenge of ownerID on the platform
// account findable for the bot, which knows the account but not the user.
func addSocialChallengeOwner(ctx context.Context, redis *harukiRedis.HarukiRedisManager, platform, platformUserID, ownerID string, now time.Time) error {
	key := redis.KeyBuilder().BuildSocialVerificationOwnersKey(platform, platformUserID)
	pipe := redis.Redis.TxPipeline()
	pipe.ZRemRangeByScore(ctx, key, "-inf", strconv.FormatInt(now.Add(-socialPlatformVerifyTTL).UnixMilli(), 10))
	pipe.ZAdd(ctx, key, goredis.Z{Score: float64(now.UnixMilli()), Member: ownerID})
	pipe.ZRemRangeByRank(ctx, key, 0, -socialVerificationMaxOwners-1)
	pipe.PExpire(ctx, key, socialPlatformVerifyTTL)
	_, err := pipe.Exec(ctx)
	return err
}

// openSocialChallenges reads every challenge on the platform account that is
// neither expired nor being redeemed right now.
func openSocialChallenges(ctx context.Context, redis *harukiRedis.HarukiRedisManager, platform, platformUserID string) ([]storedSocialChallenge, error) {
	keys := redis.KeyBuilder()
	owners, err := redis.Redis.ZRange(ctx, keys.BuildSocialVerificationOwnersKey(platform, platformUserID), 0, -1).Result()
	if err != nil {
		return nil, err
	}
	var open []storedSocialChallenge
	for _, owner := range owners {
		stored := storedSocialChallenge{key: keys.BuildSocialVerificationChallengeKey(platform, platformUserID, owner)}
		found, err := redis.GetCache(ctx, stored.key, &stored.encoded)
		if err != nil {
			return nil, err
		}
		if !found || strings.HasPrefix(stored.encoded, socialVerificationPendingPrefix) {
			continue
		}
		if err := jsoncodec.Unmarshal([]byte(stored.encoded), &stored.socialVerificationChallenge); err != nil || stored.OwnerID != owner || stored.StatusToken == "" {
			return nil, errUnreadableSocialChallenge
		}
		open = append(open, stored)
	}
	return open, nil
}
