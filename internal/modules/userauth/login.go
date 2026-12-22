package userauth

import (
	"strings"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

func handleLogin(
	apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers,
	turnstileVerifier harukiCloudflare.Verifier,
	userDataBuilder harukiAPIHelper.UserDataBuilder,
) fiber.Handler {
	return func(c fiber.Ctx) error {
		ctx := harukiAPIHelper.WithHTTPRequestMetadata(c.Context(), c.Get("User-Agent"), c.IP())
		logLogin := func(result string, targetUserID string, actorRole string, reason string) {
			targetType := "user"
			var targetIDPtr *string
			if targetUserID != "" {
				targetID := targetUserID
				targetIDPtr = &targetID
			}
			entry := harukiAPIHelper.BuildSystemLogEntryFromFiber(c, "user.login", result, &targetType, targetIDPtr, map[string]any{"reason": reason})
			if targetUserID != "" {
				entry.ActorUserID = &targetUserID
				roleLower := normalizeAuditRole(actorRole)
				entry.ActorRole = &roleLower
				if isAdminAuditRole(roleLower) {
					entry.ActorType = harukiAPIHelper.SystemLogActorTypeAdmin
				} else {
					entry.ActorType = harukiAPIHelper.SystemLogActorTypeUser
				}
			}
			_ = harukiAPIHelper.WriteSystemLog(ctx, apiHelper, entry)
		}

		var payload harukiAPIHelper.LoginPayload
		if err := c.Bind().Body(&payload); err != nil {
			logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "invalid_payload")
			return harukiAPIHelper.ErrorBadRequest(c, "Invalid request")
		}
		payload.Email = platformIdentity.NormalizeEmail(payload.Email)
		if payload.Email == "" {
			logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "invalid_email")
			return harukiAPIHelper.ErrorBadRequest(c, "Invalid email or password")
		}
		result, err := harukiCloudflare.Verify(c.Context(), turnstileVerifier, payload.ChallengeToken, c.IP())
		if err != nil {
			logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "challenge_service_unavailable")
			return harukiAPIHelper.ErrorInternal(c, "captcha service unavailable")
		}
		if result == nil || !result.Success {
			logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "invalid_challenge")
			return harukiAPIHelper.ErrorBadRequest(c, "Invalid Turnstile challenge")
		}
		limited, rateLimitKey, rateLimitMessage, err := checkLoginRateLimit(c, apiHelper, c.IP(), payload.Email)
		if err != nil {
			logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "rate_limit_check_failed")
			return harukiAPIHelper.ErrorInternal(c, "login service unavailable")
		}
		if limited {
			logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "rate_limited")
			return respondLoginRateLimited(c, rateLimitKey, rateLimitMessage, apiHelper)
		}
		if apiHelper == nil || apiHelper.SessionHandler == nil || !apiHelper.SessionHandler.UsesKratosProvider() {
			rollbackLoginRateLimitReservation(c, apiHelper, payload.Email)
			logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "managed_identity_required")
			return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusGone, ManagedIdentityMessage, nil)
		}
		return handleLoginViaKratos(c, apiHelper, payload, logLogin, userDataBuilder)
	}
}

func normalizeAuditRole(actorRole string) string {
	roleLower := strings.ToLower(strings.TrimSpace(actorRole))
	if roleLower == "" {
		return "user"
	}
	return roleLower
}

func isAdminAuditRole(role string) bool {
	return role == "admin" || role == "super_admin"
}

func rollbackLoginRateLimitReservation(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, email string) {
	if rollbackErr := releaseLoginRateLimitReservation(c, apiHelper, c.IP(), email); rollbackErr != nil {
		harukiLogger.Warnf("Failed to rollback login rate limit reservation for email %s: %v", email, rollbackErr)
	}
}

func finalizeLoginRateLimitReservation(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, email string) {
	if err := releaseLoginRateLimitReservation(c, apiHelper, c.IP(), email); err != nil {
		harukiLogger.Warnf("Failed to release login rate limit reservation for email %s: %v", email, err)
	}
}

func handleLoginViaKratos(
	c fiber.Ctx,
	apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers,
	payload harukiAPIHelper.LoginPayload,
	logLogin func(result string, targetUserID string, actorRole string, reason string),
	userDataBuilder harukiAPIHelper.UserDataBuilder,
) error {
	ctx := harukiAPIHelper.WithHTTPRequestMetadata(c.Context(), c.Get("User-Agent"), c.IP())

	sessionToken, err := apiHelper.SessionHandler.LoginWithKratosPassword(ctx, payload.Email, payload.Password)
	if err != nil {
		if harukiAPIHelper.IsKratosInvalidCredentialsError(err) {
			harukiLogger.Infof("Kratos login failed for email %s: invalid credentials", payload.Email)
			logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "invalid_credentials")
			return harukiAPIHelper.ErrorBadRequest(c, "Invalid email or password")
		}
		if harukiAPIHelper.IsKratosInvalidInputError(err) {
			logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "invalid_input")
			return harukiAPIHelper.ErrorBadRequest(c, "Invalid email or password")
		}
		if harukiAPIHelper.IsIdentityProviderUnavailableError(err) {
			rollbackLoginRateLimitReservation(c, apiHelper, payload.Email)
			logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "identity_provider_unavailable")
			return harukiAPIHelper.ErrorInternal(c, "login service unavailable")
		}
		rollbackLoginRateLimitReservation(c, apiHelper, payload.Email)
		logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "kratos_login_failed")
		return harukiAPIHelper.ErrorInternal(c, "login service unavailable")
	}
	revokeIssuedSession := func(stage string) {
		cleanupCtx, cancel := harukiAPIHelper.CleanupContext(ctx)
		defer cancel()
		if revokeErr := apiHelper.SessionHandler.RevokeKratosSessionByToken(cleanupCtx, sessionToken); revokeErr != nil {
			harukiLogger.Warnf("Failed to revoke issued Kratos session after %s for email %s: %v", stage, payload.Email, revokeErr)
		}
	}

	userID, err := apiHelper.SessionHandler.ResolveUserIDFromKratosSession(ctx, sessionToken, "")
	if err != nil {
		revokeIssuedSession("resolve user")
		if harukiAPIHelper.IsKratosIdentityUnmappedError(err) {
			rollbackLoginRateLimitReservation(c, apiHelper, payload.Email)
			logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "identity_unmapped")
			return harukiAPIHelper.ErrorUnauthorized(c, "invalid user session")
		}
		if harukiAPIHelper.IsIdentityProviderUnavailableError(err) {
			rollbackLoginRateLimitReservation(c, apiHelper, payload.Email)
			logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "identity_provider_unavailable")
			return harukiAPIHelper.ErrorInternal(c, "login service unavailable")
		}
		rollbackLoginRateLimitReservation(c, apiHelper, payload.Email)
		logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "resolve_identity_failed")
		return harukiAPIHelper.ErrorInternal(c, "login service unavailable")
	}

	user, err := apiHelper.DBManager.DB.User.
		Query().
		Where(userSchema.IDEQ(userID)).
		WithSocialPlatformInfo().
		WithAuthorizedSocialPlatforms(postgresql.BoundSocialGrants).
		WithGameAccountBindings().
		WithIosScriptCode().
		Only(ctx)
	if err != nil {
		revokeIssuedSession("load local user")
		if postgresql.IsNotFound(err) {
			rollbackLoginRateLimitReservation(c, apiHelper, payload.Email)
			logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "local_user_not_found")
			return harukiAPIHelper.ErrorUnauthorized(c, "invalid user session")
		}
		rollbackLoginRateLimitReservation(c, apiHelper, payload.Email)
		harukiLogger.Errorf("Kratos login succeeded but failed to query local user %s: %v", userID, err)
		logLogin(harukiAPIHelper.SystemLogResultFailure, "", "", "query_user_failed")
		return harukiAPIHelper.ErrorInternal(c, "login service unavailable")
	}
	if user.Banned {
		revokeIssuedSession("banned user")
		banMessage := "Your account has been banned"
		if user.BanReason != nil && *user.BanReason != "" {
			banMessage = "Your account has been banned: " + *user.BanReason
		}
		logLogin(harukiAPIHelper.SystemLogResultFailure, user.ID, string(user.Role), "banned")
		return harukiAPIHelper.ErrorForbidden(c, banMessage)
	}

	finalizeLoginRateLimitReservation(c, apiHelper, payload.Email)
	logLogin(harukiAPIHelper.SystemLogResultSuccess, user.ID, string(user.Role), "ok")
	ud := userDataBuilder.BuildFromDBUser(user, &sessionToken)
	resp := harukiAPIHelper.RegisterOrLoginSuccessResponse{Status: fiber.StatusOK, Message: "login success", UserData: ud}
	return harukiAPIHelper.Responses.ResponseWithStruct(c, fiber.StatusOK, &resp)
}
