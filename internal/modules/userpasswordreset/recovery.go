package userpasswordreset

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"github.com/google/uuid"
	goredis "github.com/redis/go-redis/v9"
)

const (
	// recoveryMailLifetime is how long the link and the code of a mail work.
	// A later mail does not end an earlier one, and the lifetime is longer than
	// recoveryLimitWindow: an address that gets no further mail for now has one
	// in its mailbox that still works, whoever asked for it.
	//
	// The recovery page of the front end names both periods in its texts.
	recoveryMailLifetime = 30 * time.Minute
	// recoveryRecordMargin keeps the record until Kratos has surely ended the
	// recovery by its own clock.
	recoveryRecordMargin = 5 * time.Minute

	// recoveryLimitWindow is also named by the recovery page.
	recoveryLimitWindow  = 10 * time.Minute
	recoveryIPLimit      = 20
	recoveryAddressLimit = 3

	// A request counts only if every counter has room, so requests that send
	// nothing do not use up the mails of an address. Returns 0, or the number
	// of the full counter and the time until it is empty again.
	recoveryLimitScript = `
for i = 1, #KEYS do
  if tonumber(redis.call('GET', KEYS[i]) or '0') >= tonumber(ARGV[i + 1]) then
    return {i, redis.call('PTTL', KEYS[i])}
  end
end
for i = 1, #KEYS do
  if redis.call('INCR', KEYS[i]) == 1 then
    redis.call('PEXPIRE', KEYS[i], ARGV[1])
  end
end
return {0, 0}
`
)

var errMailUnavailable = errors.New("mail is not configured")

type recoveryService struct {
	api      *harukiAPIHelper.HarukiToolboxRouterHelpers
	sendMail func(address string, message harukiSMTP.Message) error
}

func newRecoveryService(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) *recoveryService {
	return &recoveryService{api: apiHelper, sendMail: func(address string, message harukiSMTP.Message) error {
		if apiHelper.SMTPClient == nil {
			return errMailUnavailable
		}
		return apiHelper.SMTPClient.SendMessage([]string{address}, message, "")
	}}
}

func (s *recoveryService) redis() *harukiRedis.HarukiRedisManager {
	if s.api.DBManager == nil || s.api.DBManager.Redis == nil || s.api.DBManager.Redis.Redis == nil {
		return nil
	}
	return s.api.DBManager.Redis
}

// recoveryLimit is one counter of the limits on mails.
type recoveryLimit struct {
	key   string
	limit int
}

// clientLimit counts all of an IPv6 /64 as one client.
func clientLimit(ip string) recoveryLimit {
	return recoveryLimit{harukiRedis.BuildRecoveryMailRateLimitIPKey(fairslots.AddressName(ip)), recoveryIPLimit}
}

func (s *recoveryService) addressLimit(email string) recoveryLimit {
	return recoveryLimit{s.redis().KeyBuilder().BuildRecoveryMailRateLimitTargetKey(email), recoveryAddressLimit}
}

// admit counts one mail. A retryAfter above zero means that it must not be
// sent. The counters do not know whether the address has an account.
func (s *recoveryService) admit(ctx context.Context, limits ...recoveryLimit) (retryAfter time.Duration, err error) {
	keys := make([]string, 0, len(limits))
	args := []any{recoveryLimitWindow.Milliseconds()}
	for _, limit := range limits {
		keys = append(keys, limit.key)
		args = append(args, limit.limit)
	}
	result, err := s.redis().Redis.Eval(ctx, recoveryLimitScript, keys, args...).Int64Slice()
	if err != nil {
		return 0, fmt.Errorf("count recovery mails: %w", err)
	}
	if len(result) != 2 {
		return 0, fmt.Errorf("count recovery mails: %d values", len(result))
	}
	if result[0] == 0 {
		return 0, nil
	}
	return max(time.Second, time.Duration(result[1])*time.Millisecond), nil
}

// mailToAddress sends a recovery to email if an account has this address, and
// nothing otherwise.
func (s *recoveryService) mailToAddress(ctx context.Context, email string) error {
	identityID, err := s.api.SessionHandler.FindKratosIdentityIDByEmail(ctx, email)
	if harukiAPIHelper.IsKratosIdentityUnmappedError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.mail(ctx, identityID, email)
}

// mail begins a recovery and sends it to email, the current address of the
// identity. The recovery is on record before the mail leaves.
func (s *recoveryService) mail(ctx context.Context, identityID, email string) error {
	recovery, err := s.api.SessionHandler.CreateKratosRecovery(ctx, identityID, recoveryMailLifetime)
	if err != nil {
		return err
	}
	message, err := mailtemplate.Render(mailtemplate.AccountRecovery(recovery.Code, recovery.Link, recoveryMailLifetime))
	if err != nil {
		return err
	}
	if err := s.record(ctx, recovery.FlowID, identityID, email); err != nil {
		return err
	}
	return s.sendMail(email, message)
}

// record keeps that the backend began this recovery, for whom, and where the
// mail goes.
func (s *recoveryService) record(ctx context.Context, flowID, identityID, email string) error {
	flow, identity, ok := parseRecoveryIDs(flowID, identityID)
	if !ok {
		return errors.New("record a recovery: Kratos gave no valid IDs")
	}
	redis := s.redis()
	if err := redis.Redis.Set(ctx, redis.KeyBuilder().BuildRecoveryKey(flow), s.recordFor(identity, email), recoveryMailLifetime+recoveryRecordMargin).Err(); err != nil {
		return fmt.Errorf("record a recovery: %w", err)
	}
	return nil
}

func (s *recoveryService) recordFor(identityID, email string) string {
	return identityID + " " + s.redis().KeyBuilder().RecoveryAddressHash(email)
}

// began reports whether the backend began this recovery for this identity, with
// a mail to email, the address the identity has now.
//
// Only the record counts, and all of it has to match. What a flow says about
// its own origin (request_url) passes to the flow that follows an expired one,
// and the code in a flow need not be for the account the flow was begun for. A
// mail to a former address opens nothing: Kratos ends its own codes together
// with the address they went to.
func (s *recoveryService) began(ctx context.Context, flowID, identityID, email string) (bool, error) {
	redis := s.redis()
	if redis == nil {
		return false, errors.New("look up a recovery: no Redis")
	}
	record, err := redis.Redis.Get(ctx, redis.KeyBuilder().BuildRecoveryKey(flowID)).Result()
	if errors.Is(err, goredis.Nil) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("look up a recovery: %w", err)
	}
	return record == s.recordFor(identityID, email), nil
}

// fromTrustedPage reports whether the page that sent the code is one of ours.
// A recovery that ends in a browser session follows the rule for every request
// that changes something with one (see checkBrowserMutation). Kratos leaves it
// to the backend for a recovery begun through the admin API. Browsers always
// send Origin with a form, so a code without one comes from another kind of
// client.
func (s *recoveryService) fromTrustedPage(origins []string) bool {
	return len(origins) == 0 || (len(origins) == 1 && s.api.SessionHandler.TrustsBrowserOrigin(origins[0]))
}

// confirm marks email as verified, as Kratos does for the codes it mails
// itself: whoever has the code has the mailbox.
func (s *recoveryService) confirm(ctx context.Context, identityID, email string) error {
	account, err := s.api.SessionHandler.KratosRecoveryAccountByID(ctx, identityID)
	if account.IdentityID == "" {
		return err
	}
	if account.Email != email {
		return errors.New("the account has another address by now")
	}
	if account.Verified {
		return nil
	}
	return s.api.SessionHandler.SetKratosVerification(ctx, account, true)
}

// parseRecoveryIDs brings both IDs into the one form that is kept and compared.
func parseRecoveryIDs(flowID, identityID string) (flow, identity string, ok bool) {
	f, flowErr := uuid.Parse(flowID)
	i, identityErr := uuid.Parse(identityID)
	return f.String(), i.String(), flowErr == nil && identityErr == nil
}

// refuse undoes what Kratos did for a code that the backend did not send, and
// sends a mail that does work. Whatever fails here, the recovery stays refused.
func (s *recoveryService) refuse(ctx context.Context, identityID string) (userID string) {
	account := s.withdrawMark(ctx, identityID)
	if account.IdentityID == "" {
		return ""
	}
	if err := s.mailAfterRefusal(ctx, account); err != nil {
		harukiLogger.Errorf("Failed to queue the mail after a refused recovery: identity=%s err=%v", identityID, err)
	}
	return account.UserID
}

// withdrawMark takes back that the address is verified. Before Kratos asks, it
// marks the address for one of its own codes, whatever it was before. The mark
// stays where the Toolbox has the address as a verified one, and also where the
// Toolbox database gives no answer: most marks were there already. The account
// comes back empty if Kratos cannot tell which one it is.
func (s *recoveryService) withdrawMark(ctx context.Context, identityID string) harukiAPIHelper.KratosRecoveryAccount {
	account, err := s.api.SessionHandler.KratosRecoveryAccountByID(ctx, identityID)
	if err != nil {
		harukiLogger.Errorf("Failed to look up the account of a refused recovery: identity=%s err=%v", identityID, err)
		return account
	}
	if !account.Confirmed {
		if err := s.api.SessionHandler.SetKratosVerification(ctx, account, false); err != nil {
			harukiLogger.Errorf("Failed to withdraw the verification after a refused recovery: identity=%s err=%v", identityID, err)
		}
	}
	return account
}

func (s *recoveryService) mailAfterRefusal(ctx context.Context, account harukiAPIHelper.KratosRecoveryAccount) error {
	if account.Email == "" {
		return errors.New("the identity has no address")
	}
	if s.redis() == nil {
		return errors.New("no Redis")
	}
	reservation := mailnotify.ReserveRecovery()
	if reservation == nil {
		return errors.New("the queue is full")
	}
	retryAfter, err := s.admit(ctx, s.addressLimit(account.Email))
	if err != nil || retryAfter > 0 {
		// Over the limit, the mails that count towards it still work.
		reservation.Cancel()
		return err
	}
	reservation.Send(func(ctx context.Context) {
		if err := s.mail(ctx, account.IdentityID, account.Email); err != nil {
			harukiLogger.Errorf("Failed to send a recovery mail: identity=%s err=%v", account.IdentityID, err)
		}
	})
	return nil
}

// recoveryAddress returns the normalised address, or "" if no account can have it.
func recoveryAddress(raw string) string {
	email := platformIdentity.NormalizeEmail(raw)
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || domain == "" || len(email) > 254 || strings.ContainsAny(email, " \t\r\n") {
		return ""
	}
	return email
}
