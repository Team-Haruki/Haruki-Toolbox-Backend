package connections

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	goredis "github.com/redis/go-redis/v9"
)

// A user of an official bot is connected with a code: the page shows it, the
// user sends it to the bot, the bot answers with a number, and the user types
// that number into the page. The code alone is not enough, because others can
// read it in a group; the number tells the owner of the page which identity
// has sent it.
const (
	// RequestTTL is how long all of this may take.
	RequestTTL = 10 * time.Minute

	codeAlphabet = "BCDFGHJKLMNPQRSTVWXZ"
	codeLength   = 8

	// maxWrongNumbers ends a request whose number is being guessed.
	maxWrongNumbers = 3
)

// States of a request.
const (
	RequestNone    = "none"
	RequestIssued  = "issued"
	RequestClaimed = "claimed"
	// RequestCancelled is one that has ended early, for one of the reasons below.
	RequestCancelled = "cancelled"

	CancelledCodeReused  = "code_reused"  // a second identity has sent the code
	CancelledWrongNumber = "wrong_number" // the number was wrong too often
)

var (
	ErrCodeInvalid = errors.New("the code does not exist or has expired")
	ErrCodeUsed    = errors.New("somebody else has sent the code")
)

// Requests keeps the requests of users to connect a bot user, one for each.
type Requests struct {
	redis *harukiRedis.HarukiRedisManager
}

func NewRequests(redis *harukiRedis.HarukiRedisManager) (Requests, error) {
	if redis == nil || redis.Redis == nil {
		return Requests{}, errors.New("connecting requires Redis")
	}
	return Requests{redis: redis}, nil
}

// Request is the state of one.
type Request struct {
	State         string
	CancelReason  string // of a cancelled one
	ExpiresAt     time.Time
	Subject       Subject
	InGroup       bool
	confirmNumber string
	codeKey       string
}

// NumberMatches compares the number that the user typed.
func (r Request) NumberMatches(number string) bool {
	return r.State == RequestClaimed && r.confirmNumber != "" &&
		subtle.ConstantTimeCompare([]byte(r.confirmNumber), []byte(strings.TrimSpace(number))) == 1
}

var issueRequestScript = goredis.NewScript(`
local old = redis.call('HGET', KEYS[1], 'code_key')
if old then redis.call('DEL', old) end
redis.call('DEL', KEYS[1])
redis.call('HSET', KEYS[1], 'code_key', KEYS[2], 'state', 'issued')
redis.call('PEXPIRE', KEYS[1], ARGV[1])
redis.call('SET', KEYS[2], KEYS[1], 'PX', ARGV[1])
return 1
`)

// Issue starts a request, ends the one before, and returns the code to show.
func (r Requests) Issue(ctx context.Context, userID string, now time.Time) (code string, expiresAt time.Time, err error) {
	raw := make([]byte, codeLength)
	for i := range raw {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(codeAlphabet))))
		if err != nil {
			return "", time.Time{}, err
		}
		raw[i] = codeAlphabet[n.Int64()]
	}
	code = string(raw)
	keys := r.redis.KeyBuilder()
	if err := issueRequestScript.Run(ctx, r.redis.Redis,
		[]string{keys.BuildConnectionRequestKey(userID), keys.BuildConnectionCodeKey(code)}, RequestTTL.Milliseconds()).Err(); err != nil {
		return "", time.Time{}, err
	}
	return code[:4] + "-" + code[4:], now.Add(RequestTTL), nil
}

// NormalizeCode accepts a code in any case, with blanks and hyphens.
func NormalizeCode(raw string) (string, bool) {
	if len(raw) > 64 {
		return "", false
	}
	code := strings.Map(func(c rune) rune {
		if c == '-' || c == ' ' || c == '\t' || c == '\u3000' || c >= '\u2010' && c <= '\u2015' {
			return -1
		}
		return c
	}, strings.ToUpper(raw))
	if len(code) != codeLength || strings.Trim(code, codeAlphabet) != "" {
		return "", false
	}
	return code, true
}

// A request that a second identity has claimed stays as cancelled, so that the
// answer does not change when the bot repeats its question.
var claimRequestScript = goredis.NewScript(`
local request = redis.call('GET', KEYS[1])
if not request or redis.call('HGET', request, 'code_key') ~= KEYS[1] then return {'invalid'} end
local ttl = redis.call('PTTL', request)
if ttl <= 0 then return {'invalid'} end
local state = redis.call('HGET', request, 'state')
if state == 'claimed' and redis.call('HGET', request, 'platform') == ARGV[2] and redis.call('HGET', request, 'platform_user_id') == ARGV[3] then
  return {'ok', redis.call('HGET', request, 'number'), ttl}
end
if ARGV[1] ~= '1' then return {'other'} end
if state == 'claimed' then redis.call('HSET', request, 'state', 'cancelled', 'reason', 'code_reused') end
if state ~= 'issued' then return {'used'} end
redis.call('HSET', request, 'state', 'claimed', 'platform', ARGV[2], 'platform_user_id', ARGV[3], 'number', ARGV[4],
  'bot_id', ARGV[5], 'display_name', ARGV[6], 'identity_group', ARGV[7], 'in_group', ARGV[8])
return {'ok', ARGV[4], ttl}
`)

// Claimed returns the number for an identity that sends the same code again,
// and "" for everybody else. It changes nothing.
func (r Requests) Claimed(ctx context.Context, code string, identity Identity) (number string, left time.Duration, err error) {
	number, left, err = r.claim(ctx, code, "0", Subject{Identity: identity}, "", false)
	if errors.Is(err, ErrCodeInvalid) || errors.Is(err, errOtherClaim) {
		return "", 0, nil
	}
	return number, left, err
}

// Claim notes that subject has sent the code, and returns the number that the
// bot answers with. A second identity ends the request.
func (r Requests) Claim(ctx context.Context, code string, subject Subject, inGroup bool) (number string, left time.Duration, err error) {
	n, err := rand.Int(rand.Reader, big.NewInt(10000))
	if err != nil {
		return "", 0, err
	}
	return r.claim(ctx, code, "1", subject, fmt.Sprintf("%04d", n.Int64()), inGroup)
}

var errOtherClaim = errors.New("not claimed by this identity")

func (r Requests) claim(ctx context.Context, code, write string, subject Subject, number string, inGroup bool) (string, time.Duration, error) {
	answer, err := claimRequestScript.Run(ctx, r.redis.Redis, []string{r.redis.KeyBuilder().BuildConnectionCodeKey(code)},
		write, subject.Platform, subject.PlatformUserID, number, subject.BotID, subject.DisplayName, subject.IdentityGroup, strconv.FormatBool(inGroup)).Slice()
	if err != nil {
		return "", 0, err
	}
	switch answer[0] {
	case "ok":
		if len(answer) == 3 {
			number, isText := answer[1].(string)
			left, isNumber := answer[2].(int64)
			if isText && isNumber {
				return number, time.Duration(left) * time.Millisecond, nil
			}
		}
	case "invalid":
		return "", 0, ErrCodeInvalid
	case "used":
		return "", 0, ErrCodeUsed
	case "other":
		return "", 0, errOtherClaim
	}
	return "", 0, errors.New("unexpected answer to a claim")
}

// Current returns the request of userID.
func (r Requests) Current(ctx context.Context, userID string, now time.Time) (Request, error) {
	key := r.redis.KeyBuilder().BuildConnectionRequestKey(userID)
	pipe := r.redis.Redis.TxPipeline()
	fields, ttl := pipe.HGetAll(ctx, key), pipe.PTTL(ctx, key)
	if _, err := pipe.Exec(ctx); err != nil {
		return Request{}, err
	}
	f := fields.Val()
	if ttl.Val() <= 0 {
		return Request{State: RequestNone}, nil
	}
	switch f["state"] {
	case RequestIssued, RequestClaimed:
	case RequestCancelled:
		return Request{State: RequestCancelled, CancelReason: f["reason"], codeKey: f["code_key"]}, nil
	default:
		return Request{State: RequestNone}, nil
	}
	return Request{
		State:     f["state"],
		ExpiresAt: now.Add(ttl.Val()),
		Subject: Subject{
			Identity: Identity{Platform: f["platform"], PlatformUserID: f["platform_user_id"]},
			BotID:    f["bot_id"], DisplayName: f["display_name"], IdentityGroup: f["identity_group"], Source: SourceLinkCode,
		},
		InGroup:       f["in_group"] == "true",
		confirmNumber: f["number"],
		codeKey:       f["code_key"],
	}, nil
}

var wrongNumberScript = goredis.NewScript(`
if redis.call('HGET', KEYS[1], 'state') ~= 'claimed' then return 0 end
local left = tonumber(ARGV[1]) - redis.call('HINCRBY', KEYS[1], 'wrong', 1)
if left <= 0 then
  redis.call('HSET', KEYS[1], 'state', 'cancelled', 'reason', 'wrong_number')
  return 0
end
return left
`)

// WrongNumber counts a wrong number and returns how many more are allowed.
// After the last one the request has ended.
func (r Requests) WrongNumber(ctx context.Context, userID string) (left int, err error) {
	return wrongNumberScript.Run(ctx, r.redis.Redis, []string{r.redis.KeyBuilder().BuildConnectionRequestKey(userID)}, maxWrongNumbers).Int()
}

var endRequestScript = goredis.NewScript(`
local code = redis.call('HGET', KEYS[1], 'code_key')
if not code or ARGV[1] ~= '' and code ~= ARGV[1] then return 0 end
return redis.call('DEL', KEYS[1], code)
`)

// End removes the request of userID if it still is this one, or whichever there
// is for the zero Request.
func (r Requests) End(ctx context.Context, userID string, request Request) error {
	return endRequestScript.Run(ctx, r.redis.Redis, []string{r.redis.KeyBuilder().BuildConnectionRequestKey(userID)}, request.codeKey).Err()
}
