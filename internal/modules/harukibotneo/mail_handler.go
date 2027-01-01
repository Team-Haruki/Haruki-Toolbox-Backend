package harukibotneo

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

type mailSender func(to []string, msg harukiSMTP.Message, displayName string) error

// smtpMailSender leaves the client to the moment of sending.
func smtpMailSender(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) mailSender {
	return func(to []string, msg harukiSMTP.Message, displayName string) error {
		return apiHelper.SMTPClient.SendMessage(to, msg, displayName)
	}
}

// handleSendMail mails a code that serves to register a bot, and with
// appsEnabled to prove its owner.
func handleSendMail(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, appsEnabled bool) fiber.Handler {
	return sendMailHandler(apiHelper, appsEnabled, smtpMailSender(apiHelper))
}

func sendMailHandler(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, appsEnabled bool, send mailSender) fiber.Handler {
	return func(c fiber.Ctx) error {
		if !apiHelper.BotRegistrationEnabled && !appsEnabled {
			return harukiAPIHelper.ErrorForbidden(c, "registration is currently disabled")
		}
		if apiHelper.DBManager.BotDB == nil {
			return harukiAPIHelper.ErrorInternal(c, errBotDatabaseNotConfigured, "registration service unavailable")
		}

		var payload sendMailPayload
		if err := c.Bind().JSON(&payload); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
		}
		if payload.QQNumber <= 0 {
			return harukiAPIHelper.ErrorBadRequest(c, "missing qq_number")
		}

		actorID, err := usercore.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "missing user session")
		}
		qqStr := strconv.FormatInt(payload.QQNumber, 10)
		ctx := c.Context()

		// Rate limit
		limitKeys := sendMailRateLimitKeys(apiHelper, fairslots.AddressName(c.IP()), qqStr, actorID)
		limited, limitKey, limitMsg, rlErr := checkSendMailRateLimit(c, apiHelper, limitKeys)
		if rlErr != nil {
			return harukiAPIHelper.ErrorInternal(c, rlErr, "registration service unavailable")
		}
		if limited {
			return respondRateLimited(c, limitKey, limitMsg, apiHelper, sendMailRateLimitWindow)
		}

		// Generate and store code
		code, err := generateCode()
		if err != nil {
			releaseSendMailRateLimit(c, apiHelper, limitKeys)
			return harukiAPIHelper.ErrorInternal(c, err, "failed to generate verification code")
		}
		redisKey := apiHelper.DBManager.Redis.KeyBuilder().BuildBotVerifyCodeKey(actorID, qqStr)
		challenge := uuid.NewString() + "." + code
		if err := apiHelper.DBManager.Redis.SetCache(ctx, redisKey, challenge, verifyCodeTTL); err != nil {
			releaseSendMailRateLimit(c, apiHelper, limitKeys)
			return harukiAPIHelper.ErrorInternal(c, err, "failed to save verification code")
		}
		// Send email
		email := fmt.Sprintf("%s@qq.com", qqStr)
		msg, err := mailtemplate.Render(mailtemplate.BotVerificationCode(code, verifyCodeTTL))
		notSent := err != nil
		if err == nil {
			err = send([]string{email}, msg, botMailDisplayName)
			notSent = errors.Is(err, harukiSMTP.ErrMessageNotAccepted)
		}
		if err != nil {
			// Without a reply from the mail server the message may have gone
			// out. Its code then stays valid and the mail counts.
			if notSent {
				cleanupCtx, cancel := harukiAPIHelper.CleanupContext(ctx)
				defer cancel()
				if _, delErr := apiHelper.DBManager.Redis.DeleteCacheIfValueMatches(cleanupCtx, redisKey, challenge); delErr != nil {
					harukiLogger.Warnf("Failed to rollback verification code for QQ %s: %v", qqStr, delErr)
				}
				releaseSendMailRateLimit(c, apiHelper, limitKeys)
			}
			if errors.Is(err, harukiSMTP.ErrRecipientRefused) {
				harukiLogger.Warnf("A mailbox refused a code for a bot: %v", err)
				return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusUnprocessableEntity, harukiAPIHelper.MessageMailboxRefused, nil)
			}
			return harukiAPIHelper.ErrorInternal(c, err, "failed to send verification email")
		}

		return harukiAPIHelper.Responses.SuccessResponse[string](c, "verification code sent", nil)
	}
}
