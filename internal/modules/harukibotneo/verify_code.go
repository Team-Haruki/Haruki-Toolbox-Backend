package harukibotneo

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailcode"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// codeRefusal is why a submitted code does not count. fullKey is the counter
// that is full, if that is the reason, and window how long it lasts.
type codeRefusal struct {
	message string
	fullKey string
	window  time.Duration
}

func (r codeRefusal) Error() string { return r.message }

func respondCodeError(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, err error) error {
	refusal, ok := errors.AsType[codeRefusal](err)
	switch {
	case !ok:
		return harukiAPIHelper.ErrorInternal(c, err, "registration service unavailable")
	case refusal.fullKey != "":
		return respondRateLimited(c, refusal.fullKey, refusal.message, apiHelper, refusal.window)
	default:
		return refuse(c, fiber.StatusBadRequest, "mail_code_invalid", refusal.message)
	}
}

// takeCode checks the code that was mailed to a QQ number, uses it up, and
// remembers that the user can read that mailbox.
func takeCode(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, actorID string, payload registerPayload) error {
	if payload.QQNumber <= 0 {
		return codeRefusal{message: "missing qq_number"}
	}
	if strings.TrimSpace(payload.VerificationCode) == "" {
		return codeRefusal{message: "missing verification_code"}
	}
	ctx, redis := c.Context(), apiHelper.DBManager.Redis
	keys, qq := redis.KeyBuilder(), strconv.FormatInt(payload.QQNumber, 10)

	limitKey := keys.BuildBotRegisterRateLimitUserKey(actorID)
	count, err := redis.IncrementWithTTL(ctx, limitKey, registerRateLimitWindow)
	if err != nil {
		return fmt.Errorf("check register rate limit: %w", err)
	}
	if count > int64(registerActorLimit) {
		return codeRefusal{"too many registration attempts", limitKey, registerRateLimitWindow}
	}

	expired := codeRefusal{message: "verification code not found or expired"}
	codeKey := keys.BuildBotVerifyCodeKey(actorID, qq)
	var stored string
	found, err := redis.GetCache(ctx, codeKey, &stored)
	if err != nil {
		return fmt.Errorf("get verification code: %w", err)
	}
	challengeID, code, valid := strings.Cut(stored, ".")
	if !found || !valid || challengeID == "" || len(code) != verifyCodeLen {
		return expired
	}
	right := subtle.ConstantTimeCompare([]byte(payload.VerificationCode), []byte(code)) == 1
	full, err := mailcode.CountGuess(ctx, redis, actorID, right)
	if err != nil {
		return err
	}
	if full != "" {
		return codeRefusal{"too many verification attempts", full, mailcode.MissWindow}
	}
	attemptKey := keys.BuildBotVerifyAttemptKey(challengeID)
	if !right {
		limited, err := recordInvalidVerificationAttempt(ctx, redis, attemptKey, codeKey, stored)
		if err != nil {
			return fmt.Errorf("track verification attempts: %w", err)
		}
		if limited {
			return codeRefusal{message: "too many verification attempts, please request a new code"}
		}
		return codeRefusal{message: "verification code is invalid"}
	}
	consumed, err := redis.DeleteCacheIfValueMatches(ctx, codeKey, stored)
	if err != nil || !consumed {
		return expired
	}
	_ = redis.DeleteCache(ctx, attemptKey)
	if err := rememberProof(ctx, redis, actorID, qq, time.Now()); err != nil {
		// The code has served; without this the next page asks for another one.
		harukiLogger.Warnf("Bot apps: failed to remember that a QQ number is verified: %v", err)
	}
	return nil
}

// recordInvalidVerificationAttempt uses one Redis operation to increment and
// initialize the TTL. A read-then-write counter lets concurrent wrong guesses
// overwrite each other and bypass maxVerifyAttempts.
func recordInvalidVerificationAttempt(
	ctx context.Context,
	redisManager *harukiRedis.HarukiRedisManager,
	attemptKey string,
	codeKey, expectedCode string,
) (bool, error) {
	count, err := redisManager.IncrementWithTTL(ctx, attemptKey, verifyCodeTTL)
	if err != nil {
		return false, err
	}
	if count <= int64(maxVerifyAttempts) {
		return false, nil
	}
	_, _ = redisManager.DeleteCacheIfValueMatches(ctx, codeKey, expectedCode)
	// Keep the over-limit counter until its TTL expires. Deleting it here would
	// let already in-flight wrong guesses recreate the key at 1 and slip back
	// below the limit after another request crossed the threshold.
	return true, nil
}
