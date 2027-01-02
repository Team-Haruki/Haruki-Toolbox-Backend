package usersocial

import (
	"errors"
	"strings"
	"time"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	userEmailModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/useremail"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"

	"github.com/gofiber/fiber/v3"
)

var errQQNotFromAccount = errors.New("the account email does not confirm a QQ number, verify with a code")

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
		ctx := c.Context()
		userID, err := userCoreModule.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}
		result := harukiAPIHelper.SystemLogResultFailure
		reason, metadata := "unknown", map[string]any{"method": "mail_code"}
		defer func() {
			metadata["reason"] = reason
			userCoreModule.WriteUserAuditLog(c, apiHelper, "user.social_platform.qq.verify", result, userID, metadata)
		}()

		var req harukiAPIHelper.VerifyQQMailPayload
		if err := c.Bind().Body(&req); err != nil {
			reason = "invalid_payload"
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
		}
		var moved *movedQQ
		if req.UseAccountEmail {
			metadata["method"] = "account_email"
			req.QQ, err = qqOfAccountEmail(c, apiHelper, time.Now())
			if errors.Is(err, errQQNotFromAccount) {
				reason = "account_email_not_usable"
				return harukiAPIHelper.ErrorBadRequest(c, err.Error())
			}
			if err != nil {
				reason = "get_account_email_failed"
				return harukiAPIHelper.ErrorInternal(c, err, "failed to read the account email")
			}
			_, err = linkQQ(ctx, apiHelper, userID, req.QQ, false)
			if taken, ok := errors.AsType[*qqTakenError](err); ok {
				// The address may have been confirmed months ago. It is enough to hear
				// that the number is taken; the rest is for those who have a new code.
				taken.code = codeQQMoveNeedsCode
			}
		} else {
			req.QQ = strings.TrimSpace(req.QQ)
			if !validQQMailID(req.QQ) {
				reason = "invalid_payload"
				return harukiAPIHelper.ErrorBadRequest(c, "invalid QQ number")
			}
			// A refusal leaves the code usable until it expires, so the request that
			// confirms a move comes with the same one.
			err = userEmailModule.VerifyEmailHandler(c, userID, req.QQ+"@qq.com", req.OneTimePassword, apiHelper, func() (err error) {
				moved, err = linkQQ(ctx, apiHelper, userID, req.QQ, req.ConfirmMove)
				return err
			})
		}
		if taken, ok := errors.AsType[*qqTakenError](err); ok {
			reason = "social_platform_conflict"
			if taken.needsAdmin != "" {
				metadata["moveRefusal"] = taken.needsAdmin // hidden on the activity page
			}
			return harukiAPIHelper.Responses.UpdatedDataResponse(c, fiber.StatusConflict, taken.Error(), &qqTakenData{
				Code:    taken.code,
				CanMove: taken.code == codeQQBoundElsewhere,
			})
		}
		if errors.Is(err, errNoticeQueueFull) {
			reason = "notification_queue_full"
			return harukiAPIHelper.ErrorServiceUnavailable(c, err.Error())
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
		if moved != nil {
			reason = "moved"
			metadata["previousOwnerUserID"] = moved.previousOwner // hidden on the activity page
			writeQQMovedAway(c, apiHelper, moved)
		}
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
