package harukibotneo

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strconv"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/neopg"
	botUser "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/neopg/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
	"golang.org/x/crypto/bcrypt"
)

// handleRegister issues a bot credential, or resets an existing one.
//
// What the caller gets back is the contract with the other codebase: a HS256 JWT
// carrying {bot_id, credential}, signed with BotCredentialSignToken, which the
// bot then presents to Haruki-Cloud to authenticate. Both sides must be
// configured with the same signing token (haruki-toolbox-configs.yaml
// `haruki_bot.credential_sign_token`), so changing it here breaks every bot
// until Haruki-Cloud is updated too.
//
// Only a bcrypt hash of the credential is persisted, so the plaintext exists in
// exactly one response and can never be recovered. Losing it means resetting,
// and a reset invalidates the previous credential immediately and irreversibly
// — any client still holding the old one starts failing at once. Callers must
// treat this response as a one-time secret handoff.
func handleRegister(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return registerHandler(apiHelper, smtpMailSender(apiHelper))
}

func registerHandler(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, send mailSender) fiber.Handler {
	return func(c fiber.Ctx) error {
		if !apiHelper.BotRegistrationEnabled {
			return harukiAPIHelper.ErrorForbidden(c, "registration is currently disabled")
		}
		if apiHelper.DBManager.BotDB == nil {
			return harukiAPIHelper.ErrorInternal(c, errBotDatabaseNotConfigured, "registration service unavailable")
		}

		var payload registerPayload
		if err := c.Bind().JSON(&payload); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
		}

		actorID, err := usercore.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "missing user session")
		}
		qqStr := strconv.FormatInt(payload.QQNumber, 10)
		ctx := c.Context()

		if err := takeCode(c, apiHelper, actorID, payload); err != nil {
			return respondCodeError(c, apiHelper, err)
		}
		if err := rememberProof(ctx, apiHelper.DBManager.Redis, actorID, qqStr, time.Now()); err != nil {
			// Registering an app then asks for another code.
			harukiLogger.Warnf("Bot apps: failed to remember that a QQ number is verified: %v", err)
		}

		// Generate new credential
		credentialRaw := make([]byte, credentialBytes)
		if _, err := rand.Read(credentialRaw); err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to generate credential")
		}
		credentialPlain := base64.URLEncoding.EncodeToString(credentialRaw)

		hashedCredential, err := bcrypt.GenerateFromPassword([]byte(credentialPlain), bcrypt.DefaultCost)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to process credential")
		}

		// Check if already registered — update credential if so, otherwise create new
		existing, err := apiHelper.DBManager.BotDB.User.Query().
			Where(botUser.OwnerUserIDEQ(payload.QQNumber)).
			Only(ctx)
		if err != nil && !neopg.IsNotFound(err) {
			return harukiAPIHelper.ErrorInternal(c, fmt.Errorf("check bot registration: %w", err), "registration service unavailable")
		}

		var botIDStr string
		var statusCode int
		var message string

		if existing != nil {
			// Update existing credential
			_, err = existing.Update().
				SetCredential(string(hashedCredential)).
				Save(ctx)
			if err != nil {
				return harukiAPIHelper.ErrorInternal(c, err, "failed to update credential")
			}
			botIDStr = strconv.Itoa(existing.BotID)
			statusCode = fiber.StatusOK
			message = "credential reset successful"
			tellAboutReset(send, qqStr, botIDStr)
		} else {
			// Generate bot_id for new registration
			botID, err := generateUniqueBotID(ctx, apiHelper.DBManager.BotDB)
			if err != nil {
				return harukiAPIHelper.ErrorInternal(c, err, "failed to generate bot ID")
			}
			_, err = apiHelper.DBManager.BotDB.User.Create().
				SetOwnerUserID(payload.QQNumber).
				SetBotID(botID).
				SetCredential(string(hashedCredential)).
				Save(ctx)
			if err != nil {
				return harukiAPIHelper.ErrorInternal(c, err, "failed to create registration")
			}
			botIDStr = strconv.Itoa(botID)
			statusCode = fiber.StatusCreated
			message = "registration successful"
		}

		usercore.WriteUserAuditLog(c, apiHelper, "user.bot.credential.issue", harukiAPIHelper.SystemLogResultSuccess, actorID, map[string]any{
			"botId": botIDStr,
			"reset": existing != nil,
		})

		// Sign credential as JWT
		credentialJWT, err := signCredentialJWT(apiHelper.BotCredentialSignToken, botIDStr, credentialPlain)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to sign credential")
		}

		result := registrationResultData{
			BotID:      botIDStr,
			Credential: credentialJWT,
		}
		return harukiAPIHelper.Responses.UpdatedDataResponse(c, statusCode, message, &result)
	}
}

// tellAboutReset mails the owner that the credential of their bot was replaced.
// Whoever had the code may use any Toolbox account, so this goes to the QQ.
func tellAboutReset(send mailSender, qq, botID string) {
	at := time.Now()
	mailnotify.Dispatch(func(context.Context) {
		message, err := mailtemplate.Render(mailtemplate.BotCredentialReset(botID, at))
		if err == nil {
			err = send([]string{qq + "@qq.com"}, message, botMailDisplayName)
		}
		if err != nil {
			harukiLogger.Warnf("Failed to mail about the new credential of bot %s: %v", botID, err)
		}
	})
}
