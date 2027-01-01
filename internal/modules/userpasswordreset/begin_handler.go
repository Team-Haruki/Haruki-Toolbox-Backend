package userpasswordreset

import (
	"context"
	"strconv"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

const recoveryStartedMessage = "If an account uses this address, a recovery email is on its way"

type beginRecoveryPayload struct {
	Email          string `json:"email"`
	ChallengeToken string `json:"challengeToken"`
}

// handleBeginRecovery mails a recovery to an address. Everything that depends
// on whether the address has an account happens after the answer, so neither
// the answer nor its time tells.
func handleBeginRecovery(service *recoveryService, turnstileVerifier harukiCloudflare.Verifier) fiber.Handler {
	return func(c fiber.Ctx) error {
		unavailable := func() error {
			return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusServiceUnavailable, "recovery service unavailable", nil)
		}
		var payload beginRecoveryPayload
		if err := c.Bind().Body(&payload); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "Invalid payload")
		}
		email := recoveryAddress(payload.Email)
		if email == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "a valid email is required")
		}
		if problem := checkChallenge(c, turnstileVerifier, payload.ChallengeToken); problem != nil {
			return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, problem.Code, problem.Message, nil)
		}
		if service.redis() == nil || service.api.SessionHandler == nil {
			return unavailable()
		}
		// The place in the queue comes first: a request that is counted sends
		// its mail.
		reservation := mailnotify.ReserveRecovery()
		if reservation == nil {
			harukiLogger.Warnf("Refused a recovery request: the mail queue is full")
			return unavailable()
		}
		retryAfter, err := service.admit(c.Context(),
			clientLimit(c.IP()),
			service.addressLimit(email),
		)
		if err != nil {
			reservation.Cancel()
			harukiLogger.Errorf("Failed to limit a recovery request: %v", err)
			return unavailable()
		}
		if retryAfter > 0 {
			reservation.Cancel()
			auditRecoveryRequest(c, service.api, harukiAPIHelper.SystemLogResultFailure, "rate_limited")
			return tooManyRequests(c, retryAfter, "too many recovery emails requested")
		}
		// Fiber reuses the request buffer this may point into.
		email = strings.Clone(email)
		reservation.Send(func(ctx context.Context) {
			if err := service.mailToAddress(ctx, email); err != nil {
				harukiLogger.Errorf("Failed to send a recovery mail: %v", err)
			}
		})
		auditRecoveryRequest(c, service.api, harukiAPIHelper.SystemLogResultSuccess, "ok")
		return harukiAPIHelper.Responses.SuccessResponse[string](c, recoveryStartedMessage, nil)
	}
}

// checkChallenge returns why a request does not pass the human check.
func checkChallenge(c fiber.Ctx, turnstileVerifier harukiCloudflare.Verifier, token string) *fiber.Error {
	verified, err := harukiCloudflare.Verify(c.Context(), turnstileVerifier, token, c.IP())
	if err != nil {
		harukiLogger.Warnf("Failed to verify the challenge of a request for a mail: %v", err)
		return fiber.NewError(fiber.StatusServiceUnavailable, "captcha service unavailable")
	}
	if verified == nil || !verified.Success {
		return fiber.NewError(fiber.StatusBadRequest, "captcha verify failed")
	}
	return nil
}

func tooManyRequests(c fiber.Ctx, retryAfter time.Duration, message string) error {
	c.Set(fiber.HeaderRetryAfter, strconv.FormatInt(int64((retryAfter+time.Second-1)/time.Second), 10))
	return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusTooManyRequests, message, nil)
}

// auditRecoveryRequest names no account: whether there is one is not known yet.
func auditRecoveryRequest(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, result, reason string) {
	targetType := "user"
	entry := harukiAPIHelper.BuildSystemLogEntryFromFiber(c, "user.reset_password.send", result, &targetType, nil, map[string]any{"reason": reason})
	if err := harukiAPIHelper.WriteSystemLog(c.Context(), apiHelper, entry); err != nil {
		harukiLogger.Warnf("Failed to write the system log of a recovery request: %v", err)
	}
}
