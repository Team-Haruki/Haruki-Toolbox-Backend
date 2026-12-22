package oauth2

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/idp"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// Hydra hands prompt=login and max_age to the login provider: it asks for a
// login, takes any accept as one, and stamps auth_time with the time of the
// accept. Whether the user really signed in is only known to Kratos, so it is
// checked here, against the session record Kratos keeps.

// LoginPolicy decides how a login request is accepted. The zero value accepts
// any signed-in session and leaves remembering it to the browser's request.
type LoginPolicy struct {
	// EnforceFreshLogin refuses a session that is older than what prompt=login
	// or max_age asks for.
	EnforceFreshLogin bool
	// RememberSession has Hydra remember every login for its full session
	// lifespan. RP-initiated logout needs it: for a login that was not
	// remembered, Hydra sends the browser straight back to the client without
	// a logout request, and the user stays signed in here.
	RememberSession bool
	// Transactions, when set, answers the login page from login transactions.
	// They check everything EnforceFreshLogin does and more.
	Transactions *LoginTransactions
}

const (
	// oauth2CodeFreshLoginRequired is updatedData.code of the 403 answering an
	// accept with a session that is too old for the request.
	oauth2CodeFreshLoginRequired = "fresh_login_required"

	// loginSeenTTL outlives a login challenge (Hydra ttl.login_consent_request,
	// 30 minutes by default). Without its record a challenge asks for one more
	// sign-in, it never lets an old session through.
	loginSeenTTL = 2 * time.Hour
)

var errLoginFreshnessUnknown = &oauth2CodedError{
	Status:  fiber.StatusServiceUnavailable,
	Code:    "fresh_login_check_unavailable",
	Message: "cannot check the sign-in time right now, please try again later",
}

// loginDemand is what an authorization request asks of the sign-in.
type loginDemand struct {
	login   bool // prompt=login
	none    bool // prompt=none: no page may be shown
	consent bool // prompt=consent: the consent page has to be shown
	maxAge  *time.Duration
	// secondFactor is acr_values=aal2. Only login transactions check it.
	secondFactor bool
}

// parseLoginDemand reads prompt, max_age and acr_values from the request_url
// Hydra recorded, as Hydra itself reads them: the first value of each, and a
// max_age that is no number or negative asks for nothing. Hydra also takes them
// from the form of a POST but does not record them, so the docs ask for a GET.
func parseLoginDemand(requestURL string) loginDemand {
	parsed, err := url.Parse(requestURL)
	if err != nil {
		return loginDemand{}
	}
	query := parsed.Query()
	prompt := strings.Fields(query.Get("prompt"))
	demand := loginDemand{
		login:        slices.Contains(prompt, "login"),
		none:         slices.Contains(prompt, "none"),
		consent:      slices.Contains(prompt, "consent"),
		secondFactor: slices.Contains(strings.Fields(query.Get("acr_values")), idp.SecondFactor),
	}
	const maxSeconds = int64(1<<63-1) / int64(time.Second)
	if seconds, err := strconv.ParseInt(query.Get("max_age"), 10, 64); err == nil && seconds >= 0 && seconds <= maxSeconds {
		maxAge := time.Duration(seconds) * time.Second
		demand.maxAge = &maxAge
	}
	return demand
}

func (d loginDemand) fresh() bool { return d.login || d.maxAge != nil }

// notBefore is the earliest sign-in the demand accepts. A sign-in since the
// request arrived always counts; max_age accepts an older one that is recent
// enough now.
func (d loginDemand) notBefore(requested, now time.Time) time.Time {
	if !d.login && d.maxAge != nil {
		if oldest := now.Add(-*d.maxAge); oldest.Before(requested) {
			return oldest
		}
	}
	return requested
}

// loginRequestAnswer is updatedData of GET /api/oauth2/login.
type loginRequestAnswer struct {
	*hydraLoginRequestResponse
	// FreshLoginRequired says that an accept checks the time of the sign-in,
	// and FreshLoginAfter which sessions pass: those whose authenticated_at is
	// not earlier. The accept is what decides; it checks Kratos itself.
	FreshLoginRequired bool       `json:"fresh_login_required"`
	FreshLoginAfter    *time.Time `json:"fresh_login_after,omitzero"`
	// RedirectTo is where the browser has to go instead of showing the page. A
	// page that shows itself nevertheless gets there with the accept.
	RedirectTo string `json:"redirect_to,omitzero"`
}

// loginFreshness checks sign-in times for the login request endpoints.
type loginFreshness struct {
	apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers
	enforce   bool
}

// demandOf returns what the login request asks for, and nothing while the
// check is switched off.
func (f loginFreshness) demandOf(loginReq *hydraLoginRequestResponse) loginDemand {
	if !f.enforce {
		return loginDemand{}
	}
	return parseLoginDemand(loginReq.RequestURL)
}

func (f loginFreshness) answer(ctx context.Context, challenge string, loginReq *hydraLoginRequestResponse) (*loginRequestAnswer, error) {
	result := &loginRequestAnswer{hydraLoginRequestResponse: loginReq}
	demand := f.demandOf(loginReq)
	if !demand.fresh() {
		return result, nil
	}
	requested, err := f.requestedAt(ctx, challenge)
	if err != nil {
		return nil, err
	}
	notBefore := demand.notBefore(requested, time.Now()).UTC()
	result.FreshLoginRequired, result.FreshLoginAfter = true, &notBefore
	return result, nil
}

// requestedAt returns when the login request was first seen here. Hydra knows
// when it was made but does not tell (its requested_at is not part of the
// login request). The login page asks for the request right after Hydra's
// redirect and before it offers to sign in, so the first look at a challenge
// is a safe stand-in: a sign-in after it is an answer to this request.
func (f loginFreshness) requestedAt(ctx context.Context, challenge string) (time.Time, error) {
	redis, err := f.redis()
	if err != nil {
		return time.Time{}, errors.Join(errLoginFreshnessUnknown, err)
	}
	key := redis.KeyBuilder().BuildOAuth2LoginSeenKey(challenge)
	// Whole seconds, rounded down, as Hydra's own requested_at.
	now := time.Now().Unix()
	stored, err := redis.Redis.SetNX(ctx, key, now, loginSeenTTL).Result()
	if err == nil && !stored {
		now, err = redis.Redis.Get(ctx, key).Int64()
	}
	if err != nil {
		harukiLogger.Errorf("OAuth2 login request time is unavailable: %v", err)
		return time.Time{}, errors.Join(errLoginFreshnessUnknown, err)
	}
	return time.Unix(now, 0), nil
}

func (f loginFreshness) redis() (*harukiRedis.HarukiRedisManager, error) {
	if f.apiHelper == nil || f.apiHelper.DBManager == nil || f.apiHelper.DBManager.Redis == nil || f.apiHelper.DBManager.Redis.Redis == nil {
		return nil, errors.New("redis is not configured")
	}
	return f.apiHelper.DBManager.Redis, nil
}

// check returns the earliest sign-in the demand accepts and whether the
// current session is not older. The sign-in time is the authenticated_at of
// Kratos's own record of the verified session; nothing the browser sends takes
// part.
func (f loginFreshness) check(c fiber.Ctx, challenge string, demand loginDemand) (notBefore time.Time, ok bool, err error) {
	requested, err := f.requestedAt(c.Context(), challenge)
	if err != nil {
		return time.Time{}, false, err
	}
	identityID, _ := c.Locals("identityID").(string)
	sessionID, _ := c.Locals("kratosSessionID").(string)
	authenticatedAt, err := f.apiHelper.SessionHandler.KratosSessionAuthenticatedAt(c.Context(), identityID, sessionID)
	if err != nil {
		harukiLogger.Errorf("Kratos sign-in time is unavailable for an OAuth2 login: %v", err)
		return time.Time{}, false, errors.Join(errLoginFreshnessUnknown, err)
	}
	notBefore = demand.notBefore(requested, time.Now()).UTC()
	return notBefore, !authenticatedAt.Before(notBefore), nil
}

// freshLoginRequiredData is updatedData of the 403 fresh_login_required.
type freshLoginRequiredData struct {
	Code            string    `json:"code"`
	FreshLoginAfter time.Time `json:"fresh_login_after"`
}

func respondFreshLoginRequired(c fiber.Ctx, notBefore time.Time) error {
	return harukiAPIHelper.Responses.UpdatedDataResponse(c, fiber.StatusForbidden, "this application asks you to sign in again", &freshLoginRequiredData{
		Code:            oauth2CodeFreshLoginRequired,
		FreshLoginAfter: notBefore,
	})
}
