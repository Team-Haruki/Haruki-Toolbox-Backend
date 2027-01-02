package userpasswordreset

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"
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

// recordLookupTimeout bounds how long a database without an answer holds up the
// next recovery mail.
const recordLookupTimeout = 2 * time.Second

var errMailUnavailable = errors.New("mail is not configured")

const (
	// recoveryLateChange is when even a change in the settings that waited for
	// the breach service to the end, with all of its tries, is over. Until then
	// the backend looks every recoveryLatePoll whether one has ended.
	recoveryLateChange = 30 * time.Second
	recoveryLatePoll   = 2 * time.Second
)

type recoveryService struct {
	api      *harukiAPIHelper.HarukiToolboxRouterHelpers
	sendMail func(address string, message harukiSMTP.Message) error
	// settle is how long nothing may come back after a removal. For the time
	// lateChange after it that is looked at every latePoll.
	settle, lateChange, latePoll time.Duration
	// retryPause is between two tries to end sessions.
	retryPause time.Duration
}

func newRecoveryService(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) *recoveryService {
	return &recoveryService{api: apiHelper, settle: harukiAPIHelper.KratosSettleTime, lateChange: recoveryLateChange, latePoll: recoveryLatePoll, retryPause: endSessionsPause, sendMail: func(address string, message harukiSMTP.Message) error {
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

// recoveryLimit is one counter of the limits on mails and on entered codes.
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
	return s.admitWithin(ctx, recoveryLimitWindow, limits...)
}

func (s *recoveryService) admitWithin(ctx context.Context, window time.Duration, limits ...recoveryLimit) (retryAfter time.Duration, err error) {
	keys := make([]string, 0, len(limits))
	args := []any{window.Milliseconds()}
	for _, limit := range limits {
		keys = append(keys, limit.key)
		args = append(args, limit.limit)
	}
	result, err := s.redis().Redis.Eval(ctx, recoveryLimitScript, keys, args...).Int64Slice()
	if err != nil {
		return 0, fmt.Errorf("count a request: %w", err)
	}
	if len(result) != 2 {
		return 0, fmt.Errorf("count a request: %d values", len(result))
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
	err := s.sendRecovery(ctx, identityID, email)
	s.recordMail(ctx, identityID, err)
	return err
}

func (s *recoveryService) sendRecovery(ctx context.Context, identityID, email string) error {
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

// recordMail keeps for support what became of the mail. mail runs in the queue,
// after the answer to whoever asked for it, so this tells them nothing. Support is
// asked about Toolbox accounts only: without one there is no entry.
func (s *recoveryService) recordMail(ctx context.Context, identityID string, failed error) {
	if s.api.DBManager.DB == nil {
		return
	}
	lookup, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordLookupTimeout)
	defer cancel()
	userID, err := s.api.DBManager.DB.User.Query().Where(userSchema.KratosIdentityIDEQ(identityID)).OnlyID(lookup)
	if err != nil {
		if !postgresql.IsNotFound(err) {
			harukiLogger.Warnf("Failed to record a recovery mail: identity=%s err=%s", identityID, redact.Cause(err))
		}
		return
	}
	mailnotify.Record(ctx, s.api.DBManager.DB, userID, mailnotify.RecordAccountRecovery, failed)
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

// confirm hands the identity to whoever has the mailbox of email, before they
// are signed in. If nobody has shown before that the address is theirs, the ways
// to sign in may be somebody else's: they are removed, and then the address is
// marked as verified, as Kratos does for the codes it mails itself. A verified
// account keeps all of them, or a mailbox would get around the second factor.
//
// The mark counts for an account of the Toolbox only. Without one it can also
// come from a recovery that was refused, and there is nothing behind it.
//
// With an error nobody may be signed in. The address then has no mark yet, so
// the next recovery does the same again. removed names the kinds of sign-in
// methods that are gone, also with an error.
func (s *recoveryService) confirm(ctx context.Context, identityID, email string) (account harukiAPIHelper.KratosRecoveryAccount, removed []string, err error) {
	account, err = s.api.SessionHandler.KratosRecoveryAccountByID(ctx, identityID)
	if err != nil {
		return account, nil, err
	}
	if account.Email != email {
		return account, nil, errors.New("the account has another address by now")
	}
	if account.Verified && account.UserID != "" {
		return account, nil, nil
	}
	if removed, err = s.removeSignInMethods(ctx, identityID); err != nil {
		return account, removed, err
	}
	if err = s.api.SessionHandler.SetKratosVerification(ctx, account, true); err == nil {
		s.undoLateChanges(account)
	}
	return account, removed, err
}

// removeSignInMethods removes every way to sign in and ends all sessions. It is
// done when nothing has come back for a while: a change in the settings that
// was already running writes the old methods back when it ends.
func (s *recoveryService) removeSignInMethods(ctx context.Context, identityID string) (removed []string, err error) {
	sessions := s.api.SessionHandler
	err = harukiAPIHelper.AwaitKratosQuiet(ctx, s.settle, func(ctx context.Context) (acted bool, err error) {
		kinds, err := sessions.KratosSignInMethods(ctx, identityID)
		if err != nil {
			return false, err
		}
		if len(kinds) > 0 {
			if err := sessions.RemoveKratosSignInMethods(ctx, identityID, kinds); err != nil {
				return false, err
			}
			removed = slices.Compact(slices.Sorted(slices.Values(append(removed, kinds...))))
		}
		// Each time, because a sign-in that was running opens a session later.
		return len(kinds) > 0, sessions.RevokeKratosSessionsByIdentityID(ctx, identityID)
	})
	return removed, err
}

// undoLateChanges goes on looking for a while after a removal. A change that
// was still running then ends within that time. A look that fails is made up for
// by the next one. Nobody looks if the backend is restarted meanwhile. That is
// accepted: it takes such a change and a restart within the same half minute,
// and the address has no mark then, so the next recovery removes the methods.
func (s *recoveryService) undoLateChanges(recovered harukiAPIHelper.KratosRecoveryAccount) {
	go harukiBackground.Guard("looks after a recovery", func() {
		var err error
		for begun, last := time.Now(), false; !last; {
			time.Sleep(s.latePoll)
			last = time.Since(begun) >= s.lateChange
			err = s.undoLateChange(recovered, err != nil)
		}
		if err != nil {
			harukiLogger.Errorf("Not known whether a late change followed a recovery: identity=%s err=%v", recovered.IdentityID, err)
		}
	})
}

// undoLateChange is one look. A late change writes the old methods back together
// with the old state of the address, so the missing mark tells it. It has also
// ended the session of the owner, and without the mark their next recovery starts
// anew. again is set after a look that failed: the methods may be gone already,
// but not the sessions.
//
// Another address is the doing of the owner and is left alone, session and all.
// Only a new password has to wait for the breach service, so a change of the
// address from before the recovery was over when the removal had settled. And
// old methods that come back let somebody in for no longer than recoveryLatePoll,
// so there is no need to guess who made a later one. The looks go on all the
// same: a late change writes the former address back, and is told by that again.
func (s *recoveryService) undoLateChange(recovered harukiAPIHelper.KratosRecoveryAccount, again bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), recoveryHookTimeout)
	defer cancel()
	sessions := s.api.SessionHandler
	account, err := sessions.KratosRecoveryAccountByID(ctx, recovered.IdentityID)
	if harukiAPIHelper.IsKratosIdentityUnmappedError(err) {
		return nil // deleted
	}
	// What the Toolbox database would add is not needed here.
	if account.IdentityID == "" {
		return err
	}
	if account.Verified || account.Email != recovered.Email {
		return nil
	}
	if !again {
		if kinds, err := sessions.KratosSignInMethods(ctx, recovered.IdentityID); err != nil || len(kinds) == 0 {
			return err
		}
	}
	removed, err := s.removeSignInMethods(ctx, recovered.IdentityID)
	harukiLogger.Warnf("A late change after a recovery: identity=%s removed again=%v err=%v", recovered.IdentityID, removed, err)
	return err
}

// tellAboutRemoval mails the owner that earlier ways to sign in are gone.
func (s *recoveryService) tellAboutRemoval(email string) {
	mailnotify.Dispatch(func(context.Context) {
		message, err := mailtemplate.Render(mailtemplate.AccountRecoveredAnew(time.Now()))
		if err == nil {
			err = s.sendMail(email, message)
		}
		if err != nil {
			harukiLogger.Errorf("Failed to mail about removed sign-in methods: %v", err)
		}
	})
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
