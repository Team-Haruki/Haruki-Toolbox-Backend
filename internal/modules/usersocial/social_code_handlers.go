package usersocial

import (
	"fmt"
	"strings"
	"time"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	userEmailModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/useremail"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

func handleGenerateVerificationCode(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		ctx := c.Context()
		userID, err := userCoreModule.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}
		result := harukiAPIHelper.SystemLogResultFailure
		reason := "unknown"
		defer func() {
			userCoreModule.WriteUserAuditLog(c, apiHelper, "user.social_platform.code.generate", result, userID, map[string]any{
				"reason": reason,
			})
		}()

		var req harukiAPIHelper.GenerateSocialPlatformCodePayload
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
		policy, err := connections.LoadPolicy(ctx, apiHelper)
		if err != nil {
			reason = "read_settings_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to read the settings of connections")
		}
		if policy.EnabledFor(userID) {
			reason = "connections_enabled"
			return refuse(c, fiber.StatusConflict, reason, "connect the account under connections instead")
		}
		redis := apiHelper.DBManager.Redis
		userAttempts, err := redis.IncrementWithTTL(ctx, harukiRedis.BuildSocialPlatformVerificationIssueKey(userID), socialPlatformVerifyTTL)
		if err != nil {
			reason = "issue_limit_unavailable"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to check issuance limit")
		}
		if userAttempts > 15 {
			reason = "issue_limit"
			return c.SendStatus(fiber.StatusTooManyRequests)
		}
		globalAttempts, err := redis.IncrementWithTTL(ctx, harukiRedis.BuildSocialPlatformVerificationIssueKey(""), socialPlatformVerifyTTL)
		if err != nil {
			reason = "issue_limit_unavailable"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to check issuance limit")
		}
		if globalAttempts > 10000 {
			reason = "issue_limit"
			return c.SendStatus(fiber.StatusTooManyRequests)
		}
		// Do not probe cross-account binding existence here: it let an authenticated
		// user enumerate whether any (platform, user_id) is already bound. Uniqueness
		// is enforced by the unique index and surfaced as a conflict at verify/commit.
		code, err := userEmailModule.GenerateCode(false)
		if err != nil {
			reason = "generate_code_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to generate verification code")
		}
		keys := redis.KeyBuilder()
		storageKey := keys.BuildSocialVerificationChallengeKey(string(req.Platform), req.UserID, userID)
		statusToken := uuid.NewString()
		challenge, err := encodeSocialVerificationChallenge(keys, code, userID, statusToken)
		if err != nil {
			reason = "encode_verification_challenge_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to save verification state")
		}
		statusTokenKey := harukiRedis.BuildStatusTokenKey(statusToken)
		statusTokenOwnerKey := harukiRedis.BuildStatusTokenOwnerKey(statusToken)
		statusTokenBindingKey := harukiRedis.BuildStatusTokenBindingKey(statusToken)
		if err := redis.SetCachesAtomically(ctx, []harukiRedis.CacheItem{
			{Key: storageKey, Value: challenge},
			{Key: statusTokenKey, Value: "false"},
			{Key: statusTokenOwnerKey, Value: userID},
			{Key: statusTokenBindingKey, Value: socialStatusTokenBinding{Platform: string(req.Platform), UserID: req.UserID}},
		}, socialPlatformVerifyTTL); err != nil {
			reason = "save_verification_state_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to save verification state")
		}
		if err := addSocialChallengeOwner(ctx, redis, string(req.Platform), req.UserID, userID, time.Now()); err != nil {
			reason = "save_verification_state_failed"
			return harukiAPIHelper.ErrorInternal(c, fmt.Errorf("owner: %w", err), "failed to save verification state")
		}

		resp := harukiAPIHelper.GenerateSocialPlatformCodeResponse{
			Status:          fiber.StatusOK,
			Message:         "ok",
			StatusToken:     statusToken,
			OneTimePassword: code,
		}
		result = harukiAPIHelper.SystemLogResultSuccess
		reason = "ok"
		return harukiAPIHelper.Responses.ResponseWithStruct(c, fiber.StatusOK, resp)
	}
}

func handleVerificationStatus(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		ctx := c.Context()
		statusToken := c.Params("status_token")
		userID, err := userCoreModule.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}
		statusTokenOwnerKey := harukiRedis.BuildStatusTokenOwnerKey(statusToken)
		var ownerUserID string
		found, err := apiHelper.DBManager.Redis.GetCache(ctx, statusTokenOwnerKey, &ownerUserID)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, fmt.Errorf("status token owner: %w", err), "failed to get status")
		}
		if !found || !statusTokenOwnedByUser(ownerUserID, userID) {
			return harukiAPIHelper.ErrorBadRequest(c, "status token expired or not found")
		}
		statusTokenKey := harukiRedis.BuildStatusTokenKey(statusToken)
		statusTokenBindingKey := harukiRedis.BuildStatusTokenBindingKey(statusToken)
		var binding socialStatusTokenBinding
		found, err = apiHelper.DBManager.Redis.GetCache(ctx, statusTokenBindingKey, &binding)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, fmt.Errorf("status token binding: %w", err), "failed to get status")
		}
		if !found || strings.TrimSpace(binding.Platform) == "" || strings.TrimSpace(binding.UserID) == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "status token expired or not found")
		}
		var status string
		found, err = apiHelper.DBManager.Redis.GetCache(ctx, statusTokenKey, &status)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to get status")
		}
		if !found {
			return harukiAPIHelper.ErrorBadRequest(c, "status token expired or not found")
		}
		if status == "false" {
			return harukiAPIHelper.ErrorBadRequest(c, "You have not verified yet")
		}
		if status == "true" {
			info, err := apiHelper.DBManager.DB.SocialPlatformInfo.Query().Where(
				socialplatforminfo.HasUserWith(userSchema.IDEQ(userID)),
				socialplatforminfo.PlatformEQ(binding.Platform),
				socialplatforminfo.PlatformUserIDEQ(binding.UserID),
			).Only(ctx)
			if err != nil {
				if postgresql.IsNotFound(err) {
					return harukiAPIHelper.ErrorNotFound(c, "verified social platform binding not found")
				}
				return harukiAPIHelper.ErrorInternal(c, err, "failed to get social platform info")
			}
			ud := harukiAPIHelper.HarukiToolboxUserData{
				SocialPlatformInfo: &harukiAPIHelper.SocialPlatformInfo{
					Platform: info.Platform,
					UserID:   info.PlatformUserID,
					Verified: info.Verified,
				},
			}
			return harukiAPIHelper.Responses.SuccessResponse(c, "verification completed", &ud)
		}
		return harukiAPIHelper.ErrorInternal(c, fmt.Errorf("unknown status %q", status), "get status failed")
	}
}
