package userauth

import (
	"crypto/subtle"
	"strings"
	"time"

	userModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/user"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
)

const (
	registerAuditAction         = "user.register"
	registerAuditTargetTypeUser = "user"
	registerAuditActorRoleUser  = "user"

	registerReasonInvalidPayload              = "invalid_payload"
	registerReasonInvalidChallenge            = "invalid_challenge"
	registerReasonChallengeServiceUnavailable = "challenge_service_unavailable"
	registerReasonInvalidEmailOTP             = "invalid_email_otp"
	registerReasonEmailUnavailable            = "email_unavailable"
	registerReasonPasswordTooShort            = "password_too_short"
	registerReasonPasswordTooLong             = "password_too_long"
	registerReasonCreateUserFailed            = "create_user_failed"
	registerReasonOK                          = "ok"
	registerOTPAttemptLimit                   = 5
	registerOTPAttemptTTL                     = 5 * time.Minute
)

func handleRegister(
	apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers,
	turnstileVerifier harukiCloudflare.Verifier,
	userDataBuilder harukiAPIHelper.UserDataBuilder,
) fiber.Handler {
	return func(c fiber.Ctx) error {
		ctx := harukiAPIHelper.WithHTTPRequestMetadata(c.Context(), c.Get("User-Agent"), c.IP())
		logRegister := func(result string, targetUserID string, reason string) {
			targetType := registerAuditTargetTypeUser
			var targetIDPtr *string
			if targetUserID != "" {
				targetID := targetUserID
				targetIDPtr = &targetID
			}
			entry := harukiAPIHelper.BuildSystemLogEntryFromFiber(c, registerAuditAction, result, &targetType, targetIDPtr, map[string]any{"reason": reason})
			if targetUserID != "" {
				entry.ActorUserID = &targetUserID
				role := registerAuditActorRoleUser
				entry.ActorRole = &role
				entry.ActorType = harukiAPIHelper.SystemLogActorTypeUser
			}
			_ = harukiAPIHelper.WriteSystemLog(ctx, apiHelper, entry)
		}

		var req harukiAPIHelper.RegisterPayload
		if err := c.Bind().Body(&req); err != nil {
			logRegister(harukiAPIHelper.SystemLogResultFailure, "", registerReasonInvalidPayload)
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request payload")
		}
		req.Email = platformIdentity.NormalizeEmail(req.Email)
		if req.Email == "" {
			logRegister(harukiAPIHelper.SystemLogResultFailure, "", registerReasonEmailUnavailable)
			return harukiAPIHelper.ErrorBadRequest(c, "email is required")
		}
		vresp, err := harukiCloudflare.Verify(c.Context(), turnstileVerifier, req.ChallengeToken, c.IP())
		if err != nil {
			logRegister(harukiAPIHelper.SystemLogResultFailure, "", registerReasonChallengeServiceUnavailable)
			return harukiAPIHelper.ErrorInternal(c, "captcha service unavailable")
		}
		if vresp == nil || !vresp.Success {
			logRegister(harukiAPIHelper.SystemLogResultFailure, "", registerReasonInvalidChallenge)
			return harukiAPIHelper.ErrorBadRequest(c, "invalid challenge token")
		}
		verified, err := verifyEmailOTP(c, apiHelper, req.Email, req.OneTimePassword)
		if err != nil {
			logRegister(harukiAPIHelper.SystemLogResultFailure, "", registerReasonInvalidEmailOTP)
			return harukiAPIHelper.ErrorInternal(c, "redis error")
		}
		if !verified {
			logRegister(harukiAPIHelper.SystemLogResultFailure, "", registerReasonInvalidEmailOTP)
			return harukiAPIHelper.ErrorBadRequest(c, "invalid or expired verification code")
		}
		if err := checkEmailAvailability(c, apiHelper, req.Email); err != nil {
			logRegister(harukiAPIHelper.SystemLogResultFailure, "", registerReasonEmailUnavailable)
			return harukiAPIHelper.RespondError(c, err)
		}
		if userModule.IsPasswordTooShort(req.Password) {
			logRegister(harukiAPIHelper.SystemLogResultFailure, "", registerReasonPasswordTooShort)
			return harukiAPIHelper.ErrorBadRequest(c, userModule.PasswordTooShortMessage)
		}
		if userModule.IsPasswordTooLong(req.Password) {
			logRegister(harukiAPIHelper.SystemLogResultFailure, "", registerReasonPasswordTooLong)
			return harukiAPIHelper.ErrorBadRequest(c, userModule.PasswordTooLongMessage)
		}
		if apiHelper != nil && apiHelper.SessionHandler != nil && apiHelper.SessionHandler.UsesKratosProvider() {
			return handleRegisterViaKratos(c, apiHelper, req, logRegister, userDataBuilder)
		}
		logRegister(harukiAPIHelper.SystemLogResultFailure, "", "managed_identity_required")
		return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusGone, ManagedIdentityMessage, nil)
	}
}

func verifyEmailOTP(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, email, otp string) (bool, error) {
	ctx := harukiAPIHelper.WithHTTPRequestMetadata(c.Context(), c.Get("User-Agent"), c.IP())
	email = platformIdentity.NormalizeEmail(email)
	attemptKey := apiHelper.DBManager.Redis.KeyBuilder().BuildOTPAttemptKey(email)
	attemptCount, err := apiHelper.DBManager.Redis.IncrementWithTTL(ctx, attemptKey, registerOTPAttemptTTL)
	if err != nil {
		harukiLogger.Errorf("Failed to update OTP attempt count: %v", err)
		return false, err
	}
	if attemptCount > registerOTPAttemptLimit {
		return false, nil
	}

	redisKey := apiHelper.DBManager.Redis.KeyBuilder().BuildEmailVerifyKey(email)
	var storedOTP string
	found, err := apiHelper.DBManager.Redis.GetCache(ctx, redisKey, &storedOTP)
	if err != nil {
		harukiLogger.Errorf("Failed to get OTP from redis: %v", err)
		return false, err
	}
	if !found || subtle.ConstantTimeCompare([]byte(storedOTP), []byte(otp)) != 1 {
		return false, nil
	}

	consumed, err := apiHelper.DBManager.Redis.DeleteCacheIfValueMatches(ctx, redisKey, storedOTP)
	if err != nil {
		harukiLogger.Errorf("Failed to consume OTP code: %v", err)
		return false, err
	}
	if !consumed {
		return false, nil
	}
	if delErr := apiHelper.DBManager.Redis.DeleteCache(ctx, attemptKey); delErr != nil {
		harukiLogger.Warnf("Failed to clear OTP attempt key for %s: %v", email, delErr)
	}
	return true, nil
}

// checkEmailAvailability refuses the email of an account that already has a
// Kratos identity. An account without one is from before Kratos: its owner, who
// has just proved the mailbox, registers to get an identity linked to it
// (kratos_auto_link_by_email).
func checkEmailAvailability(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, email string) *fiber.Error {
	ctx := harukiAPIHelper.WithHTTPRequestMetadata(c.Context(), c.Get("User-Agent"), c.IP())
	normalizedEmail := platformIdentity.NormalizeEmail(email)
	userExists, err := apiHelper.DBManager.DB.User.Query().
		Where(userSchema.EmailEqualFold(normalizedEmail), userSchema.KratosIdentityIDNotNil(), userSchema.KratosIdentityIDNEQ("")).
		Exist(ctx)
	if err != nil {
		harukiLogger.Errorf("Failed to query user: %v", err)
		return fiber.NewError(fiber.StatusInternalServerError, "database error")
	}
	if userExists {
		released, err := apiHelper.SessionHandler.ReleaseReassignedEmail(ctx, normalizedEmail)
		if err != nil {
			harukiLogger.Warnf("Failed to check who has a registered address: %v", err)
		}
		if released {
			return nil
		}
		return fiber.NewError(fiber.StatusBadRequest, "email already in use")
	}
	return nil
}

func handleRegisterViaKratos(
	c fiber.Ctx,
	apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers,
	req harukiAPIHelper.RegisterPayload,
	logRegister func(result string, targetUserID string, reason string),
	userDataBuilder harukiAPIHelper.UserDataBuilder,
) error {
	ctx := harukiAPIHelper.WithHTTPRequestMetadata(c.Context(), c.Get("User-Agent"), c.IP())
	traits := map[string]any{}
	if name := strings.TrimSpace(req.Name); name != "" {
		traits["name"] = name
	}

	sessionToken, err := apiHelper.SessionHandler.RegisterWithKratosPassword(ctx, req.Email, req.Password, traits)
	if err != nil {
		switch {
		case harukiAPIHelper.IsKratosIdentityConflictError(err):
			logRegister(harukiAPIHelper.SystemLogResultFailure, "", registerReasonEmailUnavailable)
			return harukiAPIHelper.ErrorBadRequest(c, "email already in use")
		case harukiAPIHelper.IsKratosInvalidInputError(err), harukiAPIHelper.IsKratosInvalidCredentialsError(err):
			logRegister(harukiAPIHelper.SystemLogResultFailure, "", registerReasonInvalidPayload)
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request payload")
		case harukiAPIHelper.IsIdentityProviderUnavailableError(err):
			logRegister(harukiAPIHelper.SystemLogResultFailure, "", "identity_provider_unavailable")
			return harukiAPIHelper.ErrorInternal(c, "failed to create user")
		default:
			harukiLogger.Errorf("Kratos registration failed for email %s: %v", req.Email, err)
			logRegister(harukiAPIHelper.SystemLogResultFailure, "", registerReasonCreateUserFailed)
			return harukiAPIHelper.ErrorInternal(c, "failed to create user")
		}
	}
	revokeIssuedSession := func(stage string) {
		cleanupCtx, cancel := harukiAPIHelper.CleanupContext(ctx)
		defer cancel()
		if revokeErr := apiHelper.SessionHandler.RevokeKratosSessionByToken(cleanupCtx, sessionToken); revokeErr != nil {
			harukiLogger.Warnf("Failed to revoke issued Kratos session after %s for email %s: %v", stage, req.Email, revokeErr)
		}
	}

	userID, err := apiHelper.SessionHandler.ResolveUserIDFromKratosSession(ctx, sessionToken, "")
	if err != nil {
		revokeIssuedSession("resolve user")
		harukiLogger.Errorf("Kratos registration succeeded but resolve identity failed for email %s: %v", req.Email, err)
		logRegister(harukiAPIHelper.SystemLogResultFailure, "", "resolve_identity_failed")
		return harukiAPIHelper.ErrorInternal(c, "failed to create user")
	}

	if name := strings.TrimSpace(req.Name); name != "" {
		if _, err := apiHelper.DBManager.DB.User.Update().
			Where(userSchema.IDEQ(userID)).
			SetName(name).
			Save(ctx); err != nil {
			harukiLogger.Warnf("Failed to update provisioned user name for %s: %v", userID, err)
		}
	}

	newUser, err := apiHelper.DBManager.DB.User.
		Query().
		Where(userSchema.IDEQ(userID)).
		WithSocialPlatformInfo().
		WithAuthorizedSocialPlatforms(postgresql.BoundSocialGrants).
		WithGameAccountBindings().
		WithIosScriptCode().
		Only(ctx)
	if err != nil {
		revokeIssuedSession("load local user")
		harukiLogger.Errorf("Failed to load provisioned user %s after Kratos registration: %v", userID, err)
		logRegister(harukiAPIHelper.SystemLogResultFailure, userID, registerReasonCreateUserFailed)
		return harukiAPIHelper.ErrorInternal(c, "failed to create user")
	}

	role := string(newUser.Role)
	ud := userDataBuilder.BuildFromDBUser(newUser, &sessionToken)
	if ud.Role == nil {
		ud.Role = &role
	}
	logRegister(harukiAPIHelper.SystemLogResultSuccess, userID, registerReasonOK)
	resp := harukiAPIHelper.RegisterOrLoginSuccessResponse{Status: fiber.StatusOK, Message: "register success", UserData: ud}
	return harukiAPIHelper.Responses.ResponseWithStruct(c, fiber.StatusOK, &resp)
}
