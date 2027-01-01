package userpasswordreset

import (
	"errors"
	"strings"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"github.com/gofiber/fiber/v3"
)

type sendAddressCodePayload struct {
	ChallengeToken string `json:"challengeToken"`
}

type verifyAddressPayload struct {
	Code string `json:"code"`
}

// addressRequest is a request of a signed-in identity about its own address.
type addressRequest struct {
	c       fiber.Ctx
	service *recoveryService
	action  string
	account harukiAPIHelper.KratosRecoveryAccount
}

// load asks Kratos for the account of the session. No request names an address:
// the only one that counts is the one the identity has now.
func (r *addressRequest) load() (err error) {
	r.account.IdentityID, err = userCoreModule.CurrentKratosIdentityID(r.c)
	if err != nil {
		return err
	}
	account, err := r.service.api.SessionHandler.KratosRecoveryAccountByID(r.c.Context(), r.account.IdentityID)
	if err == nil {
		r.account = account
	}
	return err
}

func (r *addressRequest) audit(result, reason string) {
	metadata := map[string]any{"reason": reason}
	if r.account.UserID == "" {
		metadata["identityId"] = r.account.IdentityID // it has no account yet
	}
	userCoreModule.WriteUserAuditLog(r.c, r.service.api, r.action, result, r.account.UserID, metadata)
}

// refuse answers a request that the person can do something about.
func (r *addressRequest) refuse(status int, message, reason string) error {
	r.audit(harukiAPIHelper.SystemLogResultFailure, reason)
	return harukiAPIHelper.Responses.UpdatedDataResponse[string](r.c, status, message, nil)
}

func (r *addressRequest) fail(doing string, err error) error {
	if harukiAPIHelper.IsKratosIdentityUnmappedError(err) { // deleted since the session was checked
		return harukiAPIHelper.ErrorUnauthorized(r.c, "invalid user session")
	}
	harukiLogger.Errorf("Failed to %s: identity=%s err=%v", doing, r.account.IdentityID, err)
	r.audit(harukiAPIHelper.SystemLogResultFailure, "unavailable")
	return harukiAPIHelper.Responses.UpdatedDataResponse[string](r.c, fiber.StatusServiceUnavailable, "verification service unavailable", nil)
}

func (r *addressRequest) succeed(message string, verified bool) error {
	return harukiAPIHelper.Responses.SuccessResponse(r.c, message, &harukiAPIHelper.HarukiToolboxUserData{
		EmailInfo: &harukiAPIHelper.EmailInfo{Email: r.account.Email, Verified: verified},
	})
}

func (r *addressRequest) alreadyVerified() error {
	return r.succeed("email address is already verified", true)
}

// handleSendAddressCode mails a code to the address of the signed-in identity.
func handleSendAddressCode(service *recoveryService, turnstileVerifier harukiCloudflare.Verifier) fiber.Handler {
	return func(c fiber.Ctx) error {
		var payload sendAddressCodePayload
		if err := c.Bind().Body(&payload); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "Invalid payload")
		}
		if problem := checkChallenge(c, turnstileVerifier, payload.ChallengeToken); problem != nil {
			return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, problem.Code, problem.Message, nil)
		}
		r := &addressRequest{c: c, service: service, action: "user.email_verification.send"}
		if err := r.load(); err != nil {
			return r.fail("read the address to verify", err)
		}
		if r.account.Verified {
			return r.alreadyVerified()
		}
		if service.redis() == nil {
			return r.fail("limit the mails that verify an address", errors.New("no Redis"))
		}
		retryAfter, err := service.admit(c.Context(), addressClientLimit(c.IP()), service.addressCodeLimit(r.account.Email))
		if err != nil {
			return r.fail("limit the mails that verify an address", err)
		}
		if retryAfter > 0 {
			r.audit(harukiAPIHelper.SystemLogResultFailure, "rate_limited")
			return tooManyRequests(c, retryAfter, "too many verification emails requested")
		}
		if err := service.mailAddressCode(c.Context(), r.account); err != nil {
			if errors.Is(err, harukiSMTP.ErrRecipientRefused) { // nothing here is broken, and only the person can help
				harukiLogger.Warnf("A mailbox refused a code: identity=%s err=%v", r.account.IdentityID, err)
				return r.refuse(fiber.StatusUnprocessableEntity, harukiAPIHelper.MessageMailboxRefused, "mailbox_refused")
			}
			harukiLogger.Errorf("Failed to mail a code: identity=%s err=%v", r.account.IdentityID, err)
			return r.refuse(fiber.StatusServiceUnavailable, "failed to send verification email", "mail_failed")
		}
		r.audit(harukiAPIHelper.SystemLogResultSuccess, "ok")
		return r.succeed("verification code sent", false)
	}
}

// handleVerifyAddress marks the address of the signed-in identity as verified for
// a code that was mailed to it at this address.
func handleVerifyAddress(service *recoveryService) fiber.Handler {
	return func(c fiber.Ctx) error {
		var payload verifyAddressPayload
		if err := c.Bind().Body(&payload); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "Invalid payload")
		}
		r := &addressRequest{c: c, service: service, action: "user.email_verification.verify"}
		if err := r.load(); err != nil {
			return r.fail("read the address to verify", err)
		}
		if r.account.Verified { // by this code, sent twice, or in another way
			return r.alreadyVerified()
		}
		code := strings.Join(strings.Fields(payload.Code), "")
		if !isAddressCode(code) {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid verification code")
		}
		if service.redis() == nil {
			return r.fail("check a code", errors.New("no Redis"))
		}
		retryAfter, err := service.admitWithin(c.Context(), addressTryWindow, service.addressTryLimit(r.account.Email))
		if err != nil {
			return r.fail("count an entered code", err)
		}
		if retryAfter > 0 {
			r.audit(harukiAPIHelper.SystemLogResultFailure, "rate_limited")
			return tooManyRequests(c, retryAfter, "too many verification attempts")
		}
		state, err := service.checkAddressCode(c.Context(), r.account, code)
		switch {
		case err != nil:
			return r.fail("check a code", err)
		case state == addressCodeMissing:
			return r.refuse(fiber.StatusBadRequest, "verification code expired or not found", "code_expired")
		case state == addressCodeWrong:
			return r.refuse(fiber.StatusBadRequest, "invalid verification code", "code_wrong")
		}
		if err := service.markAddress(c.Context(), r.account); errors.Is(err, errAddressChanged) {
			return r.refuse(fiber.StatusConflict, "the email address has changed, please request a new code", "address_changed")
		} else if err != nil {
			return r.fail("mark an address as verified", err)
		}
		r.audit(harukiAPIHelper.SystemLogResultSuccess, "ok")
		return r.succeed("email address verified", true)
	}
}

func isAddressCode(code string) bool {
	return len(code) == addressCodeDigits && strings.Trim(code, "0123456789") == ""
}
