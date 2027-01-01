package oauth2

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// RP-Initiated Logout orchestration, mirroring the login and consent handlers.
//
// These three endpoints are ANONYMOUS on purpose, unlike consent. A logout
// challenge is reached when the user is on their way out: the Kratos session may
// already be gone, and requiring one would make logout fail exactly when it is
// most needed. The challenge itself is the credential — Hydra minted it, it is
// single-use, and it names the session being ended.
//
// Each request costs one on the Hydra admin API, so an address gets a number of
// them per minute that no person reaches, also with many people behind it.
const (
	LogoutPath = "/api/oauth2/logout"
	// LogoutRequestBodyLimit is for a body that holds a challenge and nothing
	// else. Hydra's logout challenge is a UUID.
	LogoutRequestBodyLimit = 8 << 10

	logoutRateLimitPerMinute = 60
	logoutRateLimitWindow    = time.Minute
)

// limitLogoutRequests lets requests through while Redis is not available:
// nobody should be kept from signing out by that.
func limitLogoutRequests(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		if apiHelper == nil || apiHelper.DBManager == nil || apiHelper.DBManager.Redis == nil || apiHelper.DBManager.Redis.Redis == nil {
			return c.Next()
		}
		ctx, cancel := context.WithTimeout(c.Context(), 2*time.Second)
		defer cancel()
		now := time.Now()
		slot := now.UnixNano() / int64(logoutRateLimitWindow)
		count, err := apiHelper.DBManager.Redis.IncrementWithTTL(ctx, harukiRedis.BuildOAuth2LogoutRateLimitKey(slot, fairslots.AddressName(c.IP())), 2*logoutRateLimitWindow)
		if err != nil {
			harukiLogger.Warnf("Failed to count OAuth2 logout requests: %v", err)
			return c.Next()
		}
		if count > logoutRateLimitPerMinute {
			c.Set(fiber.HeaderRetryAfter, strconv.Itoa(60-now.Second()))
			return harukiAPIHelper.Responses.UpdatedDataResponse(c, fiber.StatusTooManyRequests, "too many requests", &oauth2ErrorCodeData{Code: deviceCodeRateLimited})
		}
		return c.Next()
	}
}

func handleHydraGetLogoutRequest(hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		challenge := strings.TrimSpace(c.Query("logout_challenge"))
		if challenge == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "logout_challenge is required")
		}
		resp, err := getHydraLogoutRequest(c.Context(), hydraConfig, challenge)
		if err != nil {
			return respondHydraError(c, err, "failed to query logout request")
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "ok", resp)
	}
}

func handleHydraAcceptLogout(hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		var payload hydraLogoutPayload
		if err := bindBodyIfPresent(c, &payload); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
		}
		payload.LogoutChallenge = normalizeChallenge(payload.LogoutChallenge, c.Query("logout_challenge"))
		if payload.LogoutChallenge == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "logoutChallenge is required")
		}

		redirect, err := acceptHydraLogout(c.Context(), hydraConfig, payload.LogoutChallenge)
		if err != nil {
			return respondHydraError(c, err, "failed to accept logout request")
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "logout accepted", redirect)
	}
}

// acceptHydraLogout accepts a logout request. It takes no body; Hydra already
// knows the subject and the session from the challenge.
func acceptHydraLogout(ctx context.Context, hydraConfig *harukiOAuth2.HydraConfig, challenge string) (*hydraRedirectResponse, error) {
	return sendHydraAdminJSON(ctx, hydraConfig, http.MethodPut, "/admin/oauth2/auth/requests/logout/accept", url.Values{"logout_challenge": {challenge}}, nil)
}

func handleHydraRejectLogout(hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		var payload hydraLogoutPayload
		if err := bindBodyIfPresent(c, &payload); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
		}
		payload.LogoutChallenge = normalizeChallenge(payload.LogoutChallenge, c.Query("logout_challenge"))
		if payload.LogoutChallenge == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "logoutChallenge is required")
		}

		// Reject answers 204 with an empty body — there is nowhere to send the
		// browser, because the user chose to stay signed in. Decoding it as a
		// redirect response the way accept does would fail on the empty body, so
		// this path deliberately does not use sendHydraAdminJSON.
		if _, err := sendHydraAdminRequest(c.Context(), hydraConfig, http.MethodPut,
			"/admin/oauth2/auth/requests/logout/reject",
			url.Values{"logout_challenge": {payload.LogoutChallenge}}, nil); err != nil {
			return respondHydraError(c, err, "failed to reject logout request")
		}
		return harukiAPIHelper.Responses.SuccessResponse[string](c, "logout rejected", nil)
	}
}
