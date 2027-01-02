package usersocial

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"time"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

func handleVerifySocialPlatform(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, botVerifyConfig BotVerifyConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		token, ok := extractBearerToken(c.Get("Authorization"))
		if !ok || !botVerifyConfig.authorizes(token) {
			return harukiAPIHelper.ErrorUnauthorized(c, "invalid authorization")
		}
		ctx := c.Context()
		targetUserID := ""
		result := harukiAPIHelper.SystemLogResultFailure
		reason := "unknown"
		defer func() {
			userCoreModule.WriteUserAuditLog(c, apiHelper, "user.social_platform.verify_bot", result, targetUserID, map[string]any{
				"reason": reason,
			})
		}()

		var req harukiAPIHelper.HarukiBotVerifySocialPlatformPayload
		if err := c.Bind().Body(&req); err != nil {
			reason = "invalid_payload"
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
		}
		if !isSupportedSocialPlatform(req.Platform) {
			reason = "unsupported_platform"
			return harukiAPIHelper.ErrorBadRequest(c, "unsupported platform")
		}
		if !validSocialVerificationUserID(req.UserID) {
			reason = "invalid_platform_user_id"
			return harukiAPIHelper.ErrorBadRequest(c, "invalid platform user ID")
		}
		redis := apiHelper.DBManager.Redis
		keys := redis.KeyBuilder()
		open, err := openSocialChallenges(ctx, redis, string(req.Platform), req.UserID)
		if errors.Is(err, errUnreadableSocialChallenge) {
			reason = "invalid_verification_challenge"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to get verification key")
		}
		if err != nil {
			reason = "get_verification_key_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to get verification key")
		}
		if len(open) == 0 {
			reason = "verification_key_not_found"
			return harukiAPIHelper.ErrorBadRequest(c, "verification key expired or not found")
		}
		// Several users can have asked for this account. The code decides whose
		// challenge it is, and every submission is a guess at all of them.
		var matches []storedSocialChallenge
		usable, exhausted := 0, false
		for _, candidate := range open {
			attemptKey := keys.BuildSocialVerificationChallengeAttemptKey(candidate.StatusToken)
			count, err := redis.IncrementWithTTL(ctx, attemptKey, socialPlatformVerifyTTL)
			if err != nil {
				reason = "reserve_attempt_failed"
				return harukiAPIHelper.ErrorInternal(c, fmt.Errorf("reserve verification attempt: %w", err), "failed to save verification state")
			}
			digest := keys.SocialVerificationCodeDigest(candidate.StatusToken, req.OneTimePassword)
			match := subtle.ConstantTimeCompare([]byte(digest), []byte(candidate.CodeDigest)) == 1
			if count > socialPlatformVerifyMaxAttempts {
				exhausted = exhausted || match
				continue
			}
			usable++
			if match {
				matches = append(matches, candidate)
			}
		}
		if usable == 0 || exhausted && len(matches) == 0 {
			reason = "too_many_attempts"
			return harukiAPIHelper.ErrorBadRequest(c, "too many verification attempts, please generate a new code")
		}
		// The same code on two challenges does not say who the account belongs to.
		if len(matches) != 1 {
			reason = "invalid_one_time_password"
			return harukiAPIHelper.ErrorUnauthorized(c, "invalid one time password")
		}
		challenge := matches[0]
		storageKey, encodedChallenge := challenge.key, challenge.encoded

		pending := socialVerificationPendingPrefix + challenge.StatusToken
		reserved, err := redis.ReplaceCacheStringIfValueMatches(ctx, storageKey, encodedChallenge, pending)
		if err != nil {
			reason = "consume_verification_challenge_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to save verification state")
		}
		if !reserved {
			reason = "verification_key_not_found"
			return harukiAPIHelper.ErrorBadRequest(c, "verification key expired or not found")
		}
		// Keep the in-flight generation at its original expiry. A definite
		// pre-commit failure can release it without overwriting a new issuance.
		restoreChallenge := true
		defer func() {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			var cleanupErr error
			if restoreChallenge {
				_, cleanupErr = redis.ReplaceCacheStringIfValueMatches(cleanupCtx, storageKey, pending, encodedChallenge)
			} else {
				_, cleanupErr = redis.DeleteCacheIfValueMatches(cleanupCtx, storageKey, pending)
			}
			if cleanupErr != nil {
				harukiLogger.Warnf("Failed to finalize social platform verification challenge: %v", cleanupErr)
			}
		}()
		targetUserID = challenge.OwnerID

		exists, err := apiHelper.DBManager.DB.SocialPlatformInfo.Query().
			Where(socialplatforminfo.PlatformEQ(string(req.Platform)),
				socialplatforminfo.PlatformUserID(req.UserID)).
			Exist(ctx)
		if err != nil {
			reason = "query_social_platform_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query database")
		}
		if exists {
			restoreChallenge = false
			reason = "social_platform_conflict"
			return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusConflict, "this social platform account is already bound", nil)
		}

		unlock, err := userCoreModule.LockUserAndIdentity(ctx, apiHelper.DBManager.DB, challenge.OwnerID, string(req.Platform), req.UserID)
		if err != nil {
			reason = userCoreModule.LockFailureReason(err, "lock_social_platform_failed")
			if refusal, ok := err.(*fiber.Error); ok && refusal.Code < fiber.StatusInternalServerError {
				// The user is banned or deleted, which ends the code. The answer
				// goes to a chat, which is not the place to say so.
				restoreChallenge = false
				return harukiAPIHelper.ErrorBadRequest(c, "verification key expired or not found")
			}
			return userCoreModule.RespondFiberOrInternal(c, err, "failed to update social platform info")
		}
		defer unlock()
		policy, err := connections.LoadPolicy(ctx, apiHelper)
		if err != nil {
			reason = "read_settings_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to read the settings of connections")
		}
		if policy.EnabledFor(challenge.OwnerID) {
			// The code is from before that. The link would open every account.
			restoreChallenge = false
			reason = "connections_enabled"
			return harukiAPIHelper.ErrorBadRequest(c, "verification key expired or not found")
		}
		taken, err := connections.VerifiedByOther(ctx, apiHelper.DBManager.DB, challenge.OwnerID,
			connections.Identity{Platform: string(req.Platform), PlatformUserID: req.UserID})
		if err != nil {
			reason = "query_social_platform_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query database")
		}
		if taken {
			restoreChallenge = false
			reason = "social_platform_conflict"
			return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusConflict, "this social platform account is already bound", nil)
		}

		tx, err := apiHelper.DBManager.DB.Tx(ctx)
		if err != nil {
			reason = "start_transaction_failed"
			return harukiAPIHelper.ErrorInternal(c, fmt.Errorf("start transaction: %w", err), "failed to update social platform info")
		}

		if _, err := tx.SocialPlatformInfo.
			Create().
			SetPlatform(string(req.Platform)).
			SetPlatformUserID(req.UserID).
			SetVerified(true).
			SetUserID(challenge.OwnerID).
			Save(ctx); err != nil {
			_ = tx.Rollback()
			if postgresql.IsConstraintError(err) {
				restoreChallenge = false
				reason = "social_platform_conflict"
				return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusConflict, "this social platform account is already bound", nil)
			}
			reason = "create_social_platform_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to update social platform info")
		}

		statusTokenKey := harukiRedis.BuildStatusTokenKey(challenge.StatusToken)
		if err := apiHelper.DBManager.Redis.SetCache(ctx, statusTokenKey, "true", socialPlatformVerifyTTL); err != nil {
			_ = tx.Rollback()
			reason = "set_status_token_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to save status token")
		}

		// An unsuccessful Commit can have an unknown outcome. Only restore a
		// challenge when this transaction has never attempted a commit.
		restoreChallenge = false
		if err := tx.Commit(); err != nil {
			if resetErr := apiHelper.DBManager.Redis.SetCache(ctx, statusTokenKey, "false", socialPlatformVerifyTTL); resetErr != nil {
				harukiLogger.Warnf("Failed to restore social platform status token after commit failure: %v", resetErr)
			}
			reason = "commit_transaction_failed"
			return harukiAPIHelper.ErrorInternal(c, fmt.Errorf("commit: %w", err), "failed to update social platform info")
		}

		result = harukiAPIHelper.SystemLogResultSuccess
		reason = "ok"
		return harukiAPIHelper.Responses.SuccessResponse[string](c, "social platform verified", nil)
	}
}
