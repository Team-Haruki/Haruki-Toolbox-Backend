package usersocial

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	goredis "github.com/redis/go-redis/v9"
)

// The endpoint that issued a challenge is gone, and nothing in the production
// code writes one any more. What follows is the writing half of that endpoint,
// so that the tests of POST /api/verify-social-platform find in Redis what the
// endpoint left there.

// socialVerificationMaxOwners bounded the challenges that a submitted code was
// compared with. Past it, the oldest one of the account gave way.
const socialVerificationMaxOwners = 64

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

// issueSocialChallenge leaves in Redis what the endpoint left when ownerID
// asked for a code for a QQ account: the challenge, in the place of an earlier
// one of the same user for that account, its status, and the user among those
// with a challenge on the account. The endpoint wrote two more keys, which only
// the removed status endpoint read.
func issueSocialChallenge(t *testing.T, redis *harukiRedis.HarukiRedisManager, platformUserID, ownerID, code, statusToken string) {
	t.Helper()
	keys := redis.KeyBuilder()
	challenge, err := encodeSocialVerificationChallenge(keys, code, ownerID, statusToken)
	if err != nil {
		t.Fatal(err)
	}
	if err := redis.SetCache(t.Context(), keys.BuildSocialVerificationChallengeKey("qq", platformUserID, ownerID), challenge, socialPlatformVerifyTTL); err != nil {
		t.Fatal(err)
	}
	if err := redis.SetCache(t.Context(), harukiRedis.BuildStatusTokenKey(statusToken), "false", socialPlatformVerifyTTL); err != nil {
		t.Fatal(err)
	}
	if err := addSocialChallengeOwner(t.Context(), redis, "qq", platformUserID, ownerID, time.Now()); err != nil {
		t.Fatal(err)
	}
}
