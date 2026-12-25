package harukibotneo

import (
	"fmt"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// sendMailRateLimitKeys names the counters of one code mail, in the order of
// the rateLimitLimitedBy markers: sender address, recipient, signed-in user,
// that user to that recipient.
func sendMailRateLimitKeys(helper *harukiAPIHelper.HarukiToolboxRouterHelpers, clientIP, qq, actorID string) []string {
	keys := helper.DBManager.Redis.KeyBuilder()
	return []string{
		harukiRedis.BuildBotSendMailRateLimitIPKey(clientIP),
		keys.BuildBotSendMailRateLimitTargetKey(qq),
		keys.BuildBotSendMailRateLimitActorKey(actorID),
		keys.BuildBotSendMailRateLimitPairKey(actorID, qq),
	}
}

func checkSendMailRateLimit(c fiber.Ctx, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, keys []string) (limited bool, key string, message string, err error) {
	marker, err := helper.DBManager.Redis.Redis.Eval(
		c.Context(),
		sendMailRateLimitScript,
		keys,
		sendMailIPLimit,
		sendMailTargetLimit,
		sendMailActorLimit,
		sendMailPairLimit,
		sendMailRateLimitWindow.Milliseconds(),
	).Int64()
	if err != nil {
		harukiLogger.Errorf("Failed to check send mail rate limit: %v", err)
		return false, "", "", err
	}

	switch marker {
	case rateLimitLimitedByIP:
		return true, keys[0], "too many requests from this IP", nil
	case rateLimitLimitedByTarget:
		return true, keys[1], "too many verification emails sent to this QQ", nil
	case rateLimitLimitedByActor:
		return true, keys[2], "too many verification emails sent by this user", nil
	case rateLimitLimitedByPair:
		return true, keys[3], "too many verification emails sent to this QQ", nil
	case rateLimitLimitedByNone:
		return false, "", "", nil
	default:
		return false, "", "", fmt.Errorf("unexpected rate limit marker: %d", marker)
	}
}

func releaseSendMailRateLimit(c fiber.Ctx, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, keys []string) {
	ctx, cancel := harukiAPIHelper.CleanupContext(c.Context())
	defer cancel()
	_, err := helper.DBManager.Redis.Redis.Eval(ctx, sendMailRateLimitReleaseScript, keys).Result()
	if err != nil {
		harukiLogger.Warnf("Failed to release send mail rate limit reservation: %v", err)
	}
}

func respondRateLimited(c fiber.Ctx, key, message string, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, window time.Duration) error {
	retryAfter := int64(window.Seconds())
	if helper.DBManager != nil && helper.DBManager.Redis != nil && helper.DBManager.Redis.Redis != nil {
		if ttl, err := helper.DBManager.Redis.Redis.TTL(c.Context(), key).Result(); err == nil && ttl > 0 {
			retryAfter = int64(ttl.Seconds())
			if retryAfter < 1 {
				retryAfter = 1
			}
		}
	}
	c.Set("Retry-After", fmt.Sprintf("%d", retryAfter))
	return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusTooManyRequests, fmt.Sprintf("%s (retry after %ds)", message, retryAfter), nil)
}
