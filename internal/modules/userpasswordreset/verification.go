package userpasswordreset

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/fairslots"

	goredis "github.com/redis/go-redis/v9"
)

const (
	// addressCodeLifetime is also named by the page. As with a recovery a later
	// mail does not end an earlier one, and the lifetime is longer than
	// recoveryLimitWindow: an address that gets no further mail for now has a
	// code that still works.
	addressCodeLifetime = 30 * time.Minute

	// Eight digits, so that a limit for each address is enough: one for all
	// addresses together would let a few people keep everybody else from
	// registering.
	addressCodeDigits = 8
	addressCodeSpace  = 100_000_000

	// Every code that somebody enters counts for the address, whichever mail it
	// is from and whichever account enters it. A new mail does not start anew.
	addressTryWindow = time.Hour
	addressTryLimit  = 10
)

func addressClientLimit(ip string) recoveryLimit {
	return recoveryLimit{harukiRedis.BuildAddressMailRateLimitIPKey(fairslots.AddressName(ip)), recoveryIPLimit}
}

// addressCodeLimit is not the counter of the recovery mails: whoever is signed in
// with somebody else's address must not use up the mails that its owner needs.
func (s *recoveryService) addressCodeLimit(email string) recoveryLimit {
	return recoveryLimit{s.redis().KeyBuilder().BuildAddressMailRateLimitTargetKey(email), recoveryAddressLimit}
}

func (s *recoveryService) addressTryLimit(email string) recoveryLimit {
	return recoveryLimit{s.redis().KeyBuilder().BuildAddressTriesKey(email), addressTryLimit}
}

func newAddressCode() (string, error) {
	n, err := rand.Int(rand.Reader, big.NewInt(addressCodeSpace))
	if err != nil {
		return "", fmt.Errorf("make a code: %w", err)
	}
	return fmt.Sprintf("%0*d", addressCodeDigits, n), nil
}

// mailAddressCode sends a code to the address of the account. The code is on
// record before the mail leaves.
func (s *recoveryService) mailAddressCode(ctx context.Context, account harukiAPIHelper.KratosRecoveryAccount) error {
	code, err := newAddressCode()
	if err != nil {
		return err
	}
	message, err := mailtemplate.Render(mailtemplate.EmailVerificationCode(code, addressCodeLifetime))
	if err != nil {
		return err
	}
	redis, now := s.redis(), time.Now()
	key := redis.KeyBuilder().BuildAddressCodesKey(account.IdentityID)
	_, err = redis.Redis.TxPipelined(ctx, func(p goredis.Pipeliner) error {
		p.ZRemRangeByScore(ctx, key, "-inf", strconv.FormatInt(now.UnixMilli(), 10))
		p.ZAdd(ctx, key, goredis.Z{
			Score:  float64(now.Add(addressCodeLifetime).UnixMilli()),
			Member: redis.KeyBuilder().AddressCodeDigest(account.IdentityID, account.Email, code),
		})
		p.PExpire(ctx, key, addressCodeLifetime)
		return nil
	})
	if err != nil {
		return fmt.Errorf("record a code: %w", err)
	}
	return s.sendMail(account.Email, message)
}

// addressCodeState is what the records say about a code.
type addressCodeState int

const (
	addressCodeMissing addressCodeState = iota // no code of this account is valid
	addressCodeWrong
	addressCodeRight
)

// checkAddressCode compares the code with those that were mailed to this account
// at the address it has now. The caller has counted the try.
//
// A right code is not used up. It proves the same until it expires, and may be
// needed again: a change in the settings that was already running writes the old
// state of the address back when it ends, see KratosSettleTime.
func (s *recoveryService) checkAddressCode(ctx context.Context, account harukiAPIHelper.KratosRecoveryAccount, code string) (addressCodeState, error) {
	redis := s.redis()
	valid, err := redis.Redis.ZRangeArgs(ctx, goredis.ZRangeArgs{
		Key:     redis.KeyBuilder().BuildAddressCodesKey(account.IdentityID),
		ByScore: true,
		Start:   "(" + strconv.FormatInt(time.Now().UnixMilli(), 10),
		Stop:    "+inf",
	}).Result()
	if err != nil {
		return addressCodeMissing, fmt.Errorf("look up a code: %w", err)
	}
	if len(valid) == 0 {
		return addressCodeMissing, nil
	}
	entered, right := []byte(redis.KeyBuilder().AddressCodeDigest(account.IdentityID, account.Email, code)), 0
	for _, digest := range valid {
		right |= subtle.ConstantTimeCompare([]byte(digest), entered)
	}
	if right != 1 {
		return addressCodeWrong, nil
	}
	return addressCodeRight, nil
}

var errAddressChanged = errors.New("the account has another address by now")

// markAddress stores that the address of the account is verified, and looks
// whether the account still has that address.
func (s *recoveryService) markAddress(ctx context.Context, account harukiAPIHelper.KratosRecoveryAccount) error {
	if err := s.api.SessionHandler.SetKratosVerification(ctx, account, true); err != nil {
		return err
	}
	now, err := s.api.SessionHandler.KratosRecoveryAccountByID(ctx, account.IdentityID)
	if err != nil {
		return err
	}
	if !now.Verified || now.Email != account.Email {
		return errAddressChanged
	}
	return nil
}
