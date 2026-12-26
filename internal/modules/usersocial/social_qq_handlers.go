package usersocial

import (
	"context"
	"errors"
	"strings"
	"time"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	userEmailModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/useremail"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"

	"github.com/gofiber/fiber/v3"
)

var (
	errQQOwnedByAnotherUser = errors.New("QQ binding already exists")
	errQQReplacement        = errors.New("unlink the existing social account before binding a different QQ number")
	errQQNotFromAccount     = errors.New("the account email does not confirm a QQ number, verify with a code")
)

// accountEmailMaxAge is how long the confirmation of an account's address also
// proves its QQ number. A number can change hands later, and the mailbox with it.
const accountEmailMaxAge = 180 * 24 * time.Hour

func handleSendQQMail(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, turnstileVerifier harukiCloudflare.Verifier) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, err := userCoreModule.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}
		var req harukiAPIHelper.SendQQMailPayload
		if err := c.Bind().Body(&req); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
		}
		req.QQ = strings.TrimSpace(req.QQ)
		if !validQQMailID(req.QQ) {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid QQ number")
		}
		if err := userEmailModule.SendEmailHandler(c, userID, req.QQ+"@qq.com", req.ChallengeToken, apiHelper, turnstileVerifier); err != nil {
			return respondQQVerificationError(c, err)
		}
		return harukiAPIHelper.Responses.SuccessResponse[string](c, "verification code sent", nil)
	}
}

func handleVerifyQQMail(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, err := userCoreModule.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}
		result := harukiAPIHelper.SystemLogResultFailure
		reason, method := "unknown", "mail_code"
		defer func() {
			userCoreModule.WriteUserAuditLog(c, apiHelper, "user.social_platform.qq.verify", result, userID, map[string]any{
				"reason": reason,
				"method": method,
			})
		}()

		var req harukiAPIHelper.VerifyQQMailPayload
		if err := c.Bind().Body(&req); err != nil {
			reason = "invalid_payload"
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
		}
		if req.UseAccountEmail {
			method = "account_email"
			req.QQ, err = qqOfAccountEmail(c, apiHelper, time.Now())
			if errors.Is(err, errQQNotFromAccount) {
				reason = "account_email_not_usable"
				return harukiAPIHelper.ErrorBadRequest(c, err.Error())
			}
			if err != nil {
				reason = "get_account_email_failed"
				return harukiAPIHelper.ErrorInternal(c, err, "failed to read the account email")
			}
			err = verifyOwnQQ(c, apiHelper, userID, req.QQ)
		} else {
			req.QQ = strings.TrimSpace(req.QQ)
			if !validQQMailID(req.QQ) {
				reason = "invalid_payload"
				return harukiAPIHelper.ErrorBadRequest(c, "invalid QQ number")
			}
			err = userEmailModule.VerifyEmailHandler(c, userID, req.QQ+"@qq.com", req.OneTimePassword, apiHelper, func() error {
				return verifyOwnQQ(c, apiHelper, userID, req.QQ)
			})
		}
		if errors.Is(err, errQQOwnedByAnotherUser) {
			reason = "social_platform_conflict"
			return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusConflict, errQQOwnedByAnotherUser.Error(), nil)
		}
		if errors.Is(err, errQQReplacement) {
			reason = "existing_social_link"
			return harukiAPIHelper.ErrorBadRequest(c, err.Error())
		}
		if err != nil {
			var verificationErr *fiber.Error
			if errors.As(err, &verificationErr) {
				reason = userCoreModule.LockFailureReason(verificationErr, "verify_email_otp_failed")
				return respondQQVerificationError(c, err)
			}
			reason = "verify_social_platform_failed"
			return harukiAPIHelper.ErrorInternal(c, err, "failed to update social platform info")
		}

		ud := harukiAPIHelper.HarukiToolboxUserData{
			SocialPlatformInfo: &harukiAPIHelper.SocialPlatformInfo{
				Platform: string(harukiAPIHelper.SocialPlatformQQ),
				UserID:   req.QQ,
				Verified: true,
			},
		}
		result = harukiAPIHelper.SystemLogResultSuccess
		reason = "ok"
		return harukiAPIHelper.Responses.SuccessResponse(c, "social platform verified", &ud)
	}
}

// qqOfAccountEmail is the QQ number that the address of the signed-in account
// proves, or errQQNotFromAccount. The identity provider is asked for the address
// and its confirmation together: users.email can still be the address before.
func qqOfAccountEmail(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, now time.Time) (string, error) {
	identityID, err := userCoreModule.CurrentKratosIdentityID(c)
	if err != nil {
		return "", err
	}
	email, confirmedAt, err := apiHelper.SessionHandler.EmailVerification(c.Context(), identityID)
	if err != nil {
		return "", err
	}
	qq, ok := qqOfMailbox(email)
	if !ok || confirmedAt.IsZero() || now.Sub(confirmedAt) > accountEmailMaxAge {
		return "", errQQNotFromAccount
	}
	return qq, nil
}

// qqOfMailbox is the QQ number whose own mailbox a normalized address is. Other
// names of a mailbox do not say which number it belongs to, and eleven digits can
// be a phone number.
func qqOfMailbox(email string) (string, bool) {
	qq, ok := strings.CutSuffix(email, "@qq.com")
	return qq, ok && len(qq) >= 5 && len(qq) <= 10 && validQQMailID(qq)
}

// verifyOwnQQ stores that the user can read the mailbox of qq. For a user of
// connections that is a connection: the link beside it would open every account,
// whatever they have chosen for the number.
func verifyOwnQQ(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, userID, qq string) error {
	policy, err := connections.LoadPolicy(c.Context(), apiHelper)
	if err != nil {
		return err
	}
	if !policy.EnabledFor(userID) {
		return verifyOwnedQQBinding(c.Context(), apiHelper.DBManager.DB, userID, qq)
	}
	identity, ok := qqIdentity(qq)
	if !ok {
		return fiber.NewError(fiber.StatusBadRequest, errInvalidQQ.Error())
	}
	// The page behind this endpoint knows one number, and shows the older link.
	other, err := apiHelper.DBManager.DB.SocialPlatformInfo.Query().Where(
		socialplatforminfo.UserSocialPlatformInfoEQ(userID),
		socialplatforminfo.VerifiedEQ(true),
		socialplatforminfo.Or(socialplatforminfo.PlatformNEQ(identity.Platform), socialplatforminfo.PlatformUserIDNEQ(qq)),
	).Exist(c.Context())
	if err != nil {
		return err
	}
	if other {
		return errQQReplacement
	}
	_, err = (&connectionHandlers{api: apiHelper}).connectVerifiedQQ(c, policy, userID, identity)
	switch {
	case errors.Is(err, connections.ErrVerifiedByOther):
		return errQQOwnedByAnotherUser
	case errors.Is(err, connections.ErrTooMany):
		return fiber.NewError(fiber.StatusConflict, err.Error())
	default:
		return err
	}
}

func verifyOwnedQQBinding(ctx context.Context, db *postgresql.Client, userID, qq string) error {
	const platform = string(harukiAPIHelper.SocialPlatformQQ)
	release, err := userCoreModule.LockUserAndIdentity(ctx, db, userID, platform, qq)
	if err != nil {
		return err
	}
	defer release()
	taken, err := connections.VerifiedByOther(ctx, db, userID, connections.Identity{Platform: platform, PlatformUserID: qq})
	if err != nil {
		return err
	}
	if taken {
		return errQQOwnedByAnotherUser
	}
	query := db.SocialPlatformInfo.Query().Where(socialplatforminfo.PlatformEQ(platform), socialplatforminfo.PlatformUserIDEQ(qq))
	row, err := query.Clone().Only(ctx)
	if postgresql.IsNotFound(err) {
		linked, err := db.SocialPlatformInfo.Query().Where(socialplatforminfo.UserSocialPlatformInfoEQ(userID)).Exist(ctx)
		if err != nil {
			return err
		}
		if linked {
			return errQQReplacement
		}
		err = db.SocialPlatformInfo.Create().SetPlatform(platform).SetPlatformUserID(qq).SetVerified(true).SetUserID(userID).Exec(ctx)
		if postgresql.IsConstraintError(err) {
			other, lookupErr := query.Where(socialplatforminfo.UserSocialPlatformInfoNEQ(userID)).Exist(ctx)
			if lookupErr == nil && other {
				return errQQOwnedByAnotherUser
			}
		}
		return err
	}
	if err != nil {
		return err
	}
	if row.UserSocialPlatformInfo != userID {
		return errQQOwnedByAnotherUser
	}
	if row.Verified {
		return nil
	}
	return db.SocialPlatformInfo.UpdateOneID(row.ID).
		Where(socialplatforminfo.UserSocialPlatformInfoEQ(userID), socialplatforminfo.PlatformEQ(platform), socialplatforminfo.PlatformUserIDEQ(qq)).
		SetVerified(true).Exec(ctx)
}

func validQQMailID(id string) bool {
	if len(id) == 0 || len(id) > 20 || id[0] == '0' {
		return false
	}
	for i := range len(id) {
		if id[i] < '0' || id[i] > '9' {
			return false
		}
	}
	return true
}

func respondQQVerificationError(c fiber.Ctx, err error) error {
	var requestErr *fiber.Error
	if errors.As(err, &requestErr) {
		return harukiAPIHelper.RespondError(c, requestErr)
	}
	return harukiAPIHelper.ErrorInternal(c, err, "verification service unavailable")
}
