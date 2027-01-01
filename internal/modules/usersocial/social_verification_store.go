package usersocial

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
)

const (
	socialPlatformVerifyTTL         = 5 * time.Minute
	socialPlatformVerifyMaxAttempts = 5
	socialVerificationPendingPrefix = "pending:"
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
