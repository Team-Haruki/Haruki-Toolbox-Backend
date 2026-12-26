package userpasswordreset

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	json "encoding/json/v2"
	"fmt"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformAuthHeader "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/authheader"
	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

const (
	// RecoveryHookPath is served on the backend port only. Oathkeeper has no
	// rule for /internal/ (architecture test TestInternalAPINotRoutedByOathkeeper).
	RecoveryHookPath = "/internal/kratos/recovery"

	// Kratos waits 30 seconds for an answer.
	recoveryHookTimeout = 15 * time.Second
	// recoveryLookupTimeout leaves time to take a mark back when Redis hangs.
	recoveryLookupTimeout    = 5 * time.Second
	maxRecoveryHookBodyBytes = 4 << 10

	// These IDs are outside the ranges of Kratos's own messages. The recovery
	// page may show its own text for them.
	recoveryRefusedMessageID = 4990001
	recoveryRefusedMessage   = "此验证码不能用于找回账号。请使用我们刚发到您邮箱的邮件：打开其中的链接，并在打开的页面输入那封邮件里的验证码。如果几分钟内没有收到，请重新发起找回。"
	foreignRecoveryMessageID = 4990002
	failedRecoveryMessageID  = 4990003
	failedRecoveryMessage    = "找回账号没有完成，您还没有登录。请稍等几分钟，然后重新发起找回。"
	foreignRecoveryMessage   = "找回账号没有完成：验证码不是从本站的页面提交的。请打开邮件里的链接，并在打开的页面输入验证码。"
)

// HookConfig is the immutable configuration of the endpoint that Kratos asks.
// Its zero value is disabled: the route is not registered.
type HookConfig struct {
	tokenSHA256 []byte
}

// ParseHookConfig validates user_system.kratos_recovery_hook_token_sha256: 64
// hex characters, or empty to leave the endpoint out. Errors name the key but
// never repeat its value.
func ParseHookConfig(tokenSHA256 string) (HookConfig, error) {
	value := strings.TrimSpace(tokenSHA256)
	if value == "" {
		return HookConfig{}, nil
	}
	sum, err := hex.DecodeString(value)
	if err != nil || len(sum) != sha256.Size {
		return HookConfig{}, fmt.Errorf("user_system.kratos_recovery_hook_token_sha256 must be %d hex characters", 2*sha256.Size)
	}
	return HookConfig{tokenSHA256: sum}, nil
}

// Enabled reports whether the endpoint is configured.
func (c HookConfig) Enabled() bool {
	return len(c.tokenSHA256) == sha256.Size
}

// authorize checks "Authorization: Bearer <token>" against the configured hash
// in constant time. Exactly one Authorization header is accepted.
func (c HookConfig) authorize(headers [][]byte) bool {
	if !c.Enabled() || len(headers) != 1 {
		return false
	}
	token, ok := platformAuthHeader.ExtractBearerToken(string(headers[0]))
	sum := sha256.Sum256([]byte(token))
	return ok && subtle.ConstantTimeCompare(sum[:], c.tokenSHA256) == 1
}

// recoveryHookPayload is what external/kratos/recovery.jsonnet makes of a
// recovery whose code was correct.
type recoveryHookPayload struct {
	FlowID     string `json:"flow_id"`
	IdentityID string `json:"identity_id"`
	// Email is the address the identity has now.
	Email string `json:"email"`
	// Origins is what the browser that sent the code said in its Origin header.
	Origins []string `json:"origins"`
}

// recoveryRefusal is the answer with which Kratos goes back to the recovery
// page and shows the message there.
type recoveryRefusal struct {
	Messages []recoveryRefusalField `json:"messages"`
}

type recoveryRefusalField struct {
	InstancePtr string                   `json:"instance_ptr"`
	Messages    []recoveryRefusalMessage `json:"messages"`
}

type recoveryRefusalMessage struct {
	ID   int    `json:"id"`
	Text string `json:"text"`
	Type string `json:"type"`
}

// handleRecoveryHook answers Kratos after a correct recovery code and before
// anybody is signed in. 204 lets the recovery go on. A refusal needs a status
// of 400 or above: Kratos then issues no session and leaves those of the
// account alone, as it does without any answer. It takes other answers for a
// yes too, such as 201, 304 and a 200 with JSON, whatever the JSON says.
func handleRecoveryHook(service *recoveryService, config HookConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		if !config.authorize(c.Request().Header.PeekAll(fiber.HeaderAuthorization)) {
			harukiLogger.Warnf("Rejected a recovery hook request without the right token")
			return harukiAPIHelper.ErrorUnauthorized(c, "unauthorized")
		}
		var payload recoveryHookPayload
		if body := c.Body(); len(body) > maxRecoveryHookBodyBytes || json.Unmarshal(body, &payload) != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "Invalid payload")
		}
		flowID, identityID, ok := parseRecoveryIDs(payload.FlowID, payload.IdentityID)
		email := platformIdentity.NormalizeEmail(payload.Email)
		if !ok || email == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "Invalid payload")
		}
		ctx, cancel := context.WithTimeout(c.Context(), recoveryHookTimeout)
		defer cancel()

		lookup, cancelLookup := context.WithTimeout(ctx, recoveryLookupTimeout)
		began, err := service.began(lookup, flowID, identityID, email)
		cancelLookup()
		if err != nil {
			harukiLogger.Errorf("Refused a recovery that could not be checked: identity=%s err=%v", identityID, err)
			service.withdrawMark(ctx, identityID)
			return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusServiceUnavailable, "recovery service unavailable", nil)
		}
		if began && !service.fromTrustedPage(payload.Origins) {
			harukiLogger.Warnf("Refused a recovery whose code came from the page of another site: identity=%s", identityID)
			return refuseRecovery(c, foreignRecoveryMessageID, foreignRecoveryMessage)
		}
		if began {
			account, removed, err := service.confirm(ctx, identityID, email)
			auditRemoval(c, service.api, account.UserID, removed, err)
			if err != nil {
				harukiLogger.Errorf("Refused a recovery that could not be finished: identity=%s err=%v", identityID, err)
				return refuseRecovery(c, failedRecoveryMessageID, failedRecoveryMessage)
			}
			if len(removed) > 0 {
				service.tellAboutRemoval(account.Email)
			}
			harukiLogger.Infof("Accepted a recovery: identity=%s", identityID)
			return c.SendStatus(fiber.StatusNoContent)
		}
		userID := service.refuse(ctx, identityID)
		harukiLogger.Warnf("Refused a recovery that the backend did not begin: identity=%s user=%s", identityID, userID)
		return refuseRecovery(c, recoveryRefusedMessageID, recoveryRefusedMessage)
	}
}

// auditRemoval records which kinds of sign-in methods a recovery removed, and
// none of what they were.
func auditRemoval(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, userID string, removed []string, failure error) {
	if len(removed) == 0 {
		return
	}
	result, targetType, target := harukiAPIHelper.SystemLogResultSuccess, "user", &userID
	if failure != nil {
		result = harukiAPIHelper.SystemLogResultFailure
	}
	if userID == "" {
		target = nil
	}
	entry := harukiAPIHelper.BuildSystemLogEntryFromFiber(c, "user.reset_password.remove_sign_in_methods", result, &targetType, target, map[string]any{"removed": removed})
	if err := harukiAPIHelper.WriteSystemLog(c.Context(), apiHelper, entry); err != nil {
		harukiLogger.Warnf("Failed to write the system log of removed sign-in methods: %v", err)
	}
}

func refuseRecovery(c fiber.Ctx, messageID int, message string) error {
	return harukiAPIHelper.Responses.ResponseWithStruct(c, fiber.StatusForbidden, recoveryRefusal{
		Messages: []recoveryRefusalField{{
			InstancePtr: "#/",
			Messages:    []recoveryRefusalMessage{{ID: messageID, Text: message, Type: "error"}},
		}},
	})
}
