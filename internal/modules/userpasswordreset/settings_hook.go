package userpasswordreset

import (
	"context"
	json "encoding/json/v2"
	"slices"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

const (
	// SettingsHookPath is served on the backend port only, like
	// RecoveryHookPath. Its last part is the method of the settings flow.
	SettingsHookPath = "/internal/kratos/settings/:method"

	// profileMethod is the one for the address and the name.
	profileMethod = "profile"

	// A person who changes many things at once is told in the last mail that no
	// more follow. An address that changes has a limit of its own, so nothing
	// else can use up the mail about it.
	changeMailWindow = time.Hour
	addressMailLimit = 3
	signInMailLimit  = 5

	endSessionsTries = 3
	endSessionsPause = time.Second
)

// signInMethodNames has every other method, by the name that a mail gives it.
var signInMethodNames = map[string]string{
	"password":      "密码",
	"passkey":       "通行密钥",
	"webauthn":      "安全密钥",
	"totp":          "验证器 App（两步验证）",
	"lookup_secret": "备用恢复码",
	"oidc":          "已关联的第三方登录",
}

// settingsHookPayload is what external/kratos/settings.jsonnet makes of a change
// that a person has made in the settings.
type settingsHookPayload struct {
	IdentityID string `json:"identity_id"`
	// SessionID is the session that made the change.
	SessionID string `json:"session_id"`
	// Email is the address the identity has now.
	Email string `json:"email"`
	// ChangedAt is the time of the change, and AddressSince when Kratos first
	// had the address.
	ChangedAt    time.Time   `json:"changed_at"`
	AddressSince []time.Time `json:"address_since"`
}

// newAddress reports whether the change brought another address. The address that
// the Toolbox has does not tell: it stays the old one until the new one is
// verified, and a changed name comes the same way.
func (p settingsHookPayload) newAddress() bool {
	return slices.ContainsFunc(p.AddressSince, func(since time.Time) bool { return !since.Before(p.ChangedAt) })
}

// handleSettingsHook learns from Kratos what somebody has changed in the
// settings. The change is stored and Kratos does not wait, so nothing here can
// stop it, and the answer only says whether the request was understood. What the
// backend changes itself never comes here: it uses the admin API.
func handleSettingsHook(service *recoveryService, config HookConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		if !config.authorize(c.Request().Header.PeekAll(fiber.HeaderAuthorization)) {
			harukiLogger.Warnf("Rejected a settings hook request without the right token")
			return harukiAPIHelper.ErrorUnauthorized(c, "unauthorized")
		}
		method := c.Params("method")
		name := signInMethodNames[method]
		if name == "" && method != profileMethod {
			return harukiAPIHelper.ErrorNotFound(c, "unknown method")
		}
		var payload settingsHookPayload
		if body := c.Body(); len(body) > maxRecoveryHookBodyBytes || json.Unmarshal(body, &payload) != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "Invalid payload")
		}
		identity, identityErr := uuid.Parse(payload.IdentityID)
		session, sessionErr := uuid.Parse(payload.SessionID)
		email := platformIdentity.NormalizeEmail(payload.Email)
		if identityErr != nil || sessionErr != nil || email == "" || payload.ChangedAt.IsZero() {
			return harukiAPIHelper.ErrorBadRequest(c, "Invalid payload")
		}
		if method == profileMethod && !payload.newAddress() {
			return c.SendStatus(fiber.StatusNoContent)
		}
		ctx, cancel := context.WithTimeout(c.Context(), recoveryHookTimeout)
		defer cancel()

		// While a new address is not verified, this is still the one before.
		address := service.accountAddress(ctx, identity.String())
		if method == profileMethod {
			service.endOtherSessions(ctx, identity.String(), session.String())
			if address == email {
				address = "" // the new address was taken back
			}
		}
		if address != "" {
			service.tellAboutChange(ctx, identity.String(), address, name)
		}
		return c.SendStatus(fiber.StatusNoContent)
	}
}

// accountAddress is the address that the Toolbox has for the identity, or "". An
// address that Kratos has not verified is not there: it may be somebody else's.
func (s *recoveryService) accountAddress(ctx context.Context, identityID string) string {
	user, err := s.api.DBManager.DB.User.Query().
		Where(userSchema.KratosIdentityIDEQ(identityID)).
		Select(userSchema.FieldEmail).
		Only(ctx)
	if err != nil {
		if !postgresql.IsNotFound(err) {
			harukiLogger.Errorf("No mail about a change in the settings, the account cannot be read: identity=%s err=%v", identityID, err)
		}
		return ""
	}
	return platformIdentity.NormalizeEmail(platformIdentity.ConfirmedEmail(user.Email))
}

// endOtherSessions does for a new address what revoke_active_sessions does for a
// new password. Kratos has no such hook for this method.
func (s *recoveryService) endOtherSessions(ctx context.Context, identityID, sessionID string) {
	for try := 1; ; try++ {
		err := s.api.SessionHandler.RevokeOtherKratosSessions(ctx, identityID, sessionID)
		if err == nil {
			return
		}
		if try == endSessionsTries || ctx.Err() != nil {
			harukiLogger.Errorf("Failed to end the other sessions after a new address: identity=%s err=%v", identityID, err)
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(s.retryPause):
		}
	}
}

// tellAboutChange mails about a new address, or about the sign-in method with
// this name.
func (s *recoveryService) tellAboutChange(ctx context.Context, identityID, address, method string) {
	kind, limit := "sign-in", int64(signInMailLimit)
	if method == "" {
		kind, limit = "address", addressMailLimit
	}
	// Without Redis nothing is counted, and a mail too many is better than none.
	var count int64
	if redis := s.redis(); redis != nil {
		count, _ = redis.IncrementWithTTL(ctx, redis.KeyBuilder().BuildSettingsMailRateLimitKey(kind, identityID), changeMailWindow)
	}
	if count > limit {
		harukiLogger.Infof("No further mail about changes in the settings for now: identity=%s", identityID)
		return
	}
	email := mailtemplate.AccountEmailChanged(time.Now(), count == limit)
	if method != "" {
		email = mailtemplate.AccountSignInMethodChanged(method, time.Now(), count == limit)
	}
	mailnotify.Dispatch(func(context.Context) {
		message, err := mailtemplate.Render(email)
		if err == nil {
			err = s.sendMail(address, message)
		}
		if err != nil {
			harukiLogger.Errorf("Failed to mail about a change in the settings: identity=%s err=%v", identityID, err)
		}
	})
}
