package oauth2

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/url"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/idp"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// With login transactions, the login page decides from the Kratos session and
// from the sign-ins the login hook reported; what Hydra remembers of the browser
// is only a hint. Every authorization request gets a transaction the first time
// the page asks for it. It belongs to one browser and is answered once.

// LoginTransactions switches them on.
type LoginTransactions struct {
	Store *idp.Store
	// KratosBrowserURL is the origin at which browsers reach Kratos.
	KratosBrowserURL string
	// FrontendURL is the site with the login page.
	FrontendURL string
	// FirstPartyClients are the IDs of our own applications.
	FirstPartyClients []string
	// LinkedLogout ends the account session with a logout by an application.
	LinkedLogout bool
}

const (
	// loginTransactionCookie holds a random name of the browser. The prefix
	// makes browsers refuse one that a sibling host tries to set.
	loginTransactionCookie = "__Host-idp_txn"

	// lostAnswerGrace is how long a signed-out browser may come back without
	// that cookie: the answer that set it did not arrive. The login page gives
	// up on a request after a minute and then repeats it.
	lostAnswerGrace = 2 * time.Minute

	// secondFactorMaxAge is how long a second factor counts after it was used.
	secondFactorMaxAge = 12 * time.Hour

	// oauth2CodeLoginStepRequired is updatedData.code of the 200 that sends the
	// browser to Kratos before the login can be accepted.
	oauth2CodeLoginStepRequired = "login_step_required"

	loginAcceptFailed = "failed to accept login request"
)

// loginStep is what the user still has to do.
type loginStep string

const (
	loginStepNone           loginStep = ""
	loginStepReauthenticate loginStep = "reauthenticate"
	loginStepSecondFactor   loginStep = "second_factor"
)

var (
	errLoginStateUnavailable = &oauth2CodedError{
		Status:  fiber.StatusServiceUnavailable,
		Code:    "login_state_unavailable",
		Message: "cannot check the sign-in right now, please try again later",
	}
	errLoginOtherBrowser = &oauth2CodedError{
		Status:  fiber.StatusForbidden,
		Code:    "login_other_browser",
		Message: "this sign-in was started in another browser, please start again from the application",
	}
	errSecondFactorSetupRequired = &oauth2CodedError{
		Status:  fiber.StatusForbidden,
		Code:    "second_factor_setup_required",
		Message: "this application needs two-step verification, please set it up in your account and start again",
	}
)

// loginStepRequired is updatedData of the 200 login_step_required. A page that
// only follows redirect_to does the right thing.
type loginStepRequired struct {
	hydraRedirectResponse
	Code string    `json:"code"`
	Step loginStep `json:"step"`
}

// loginTransactions answers the login page's requests.
type loginTransactions struct {
	hydra      *harukiOAuth2.HydraConfig
	sessions   *harukiAPIHelper.SessionHandler
	store      *idp.Store
	kratosURL  string
	loginPage  string
	remember   bool
	firstParty firstPartyClients
	now        func() time.Time
}

func newLoginTransactions(hydraConfig *harukiOAuth2.HydraConfig, sessions *harukiAPIHelper.SessionHandler, policy LoginPolicy) *loginTransactions {
	if policy.Transactions == nil {
		return nil
	}
	return &loginTransactions{
		hydra:      hydraConfig,
		sessions:   sessions,
		store:      policy.Transactions.Store,
		kratosURL:  strings.TrimRight(policy.Transactions.KratosBrowserURL, "/"),
		loginPage:  loginPageURL(policy.Transactions.FrontendURL),
		remember:   policy.RememberSession,
		firstParty: newFirstPartyClients(hydraConfig, policy),
		now:        time.Now,
	}
}

// isHydraChallenge tells whether a login challenge is spelled as Hydra spells
// it. Hydra ignores line breaks and stray bits, so that one request has many
// spellings, and each of them would be a transaction of its own here.
func isHydraChallenge(challenge string) bool {
	decoded, err := base64.URLEncoding.DecodeString(challenge)
	return err == nil && base64.URLEncoding.EncodeToString(decoded) == challenge
}

// signedInAccount is who sent a request that needs a session.
func signedInAccount(c fiber.Ctx) (account idp.Account) {
	account.IdentityID, _ = c.Locals("identityID").(string)
	account.SessionID, _ = c.Locals("kratosSessionID").(string)
	return account
}

// handleGet is GET /api/oauth2/login.
func (l *loginTransactions) handleGet(c fiber.Ctx) error {
	const failed = "failed to query login request"
	c.Set(fiber.HeaderCacheControl, "no-store")
	challenge := strings.TrimSpace(c.Query("login_challenge"))
	if challenge == "" {
		return harukiAPIHelper.ErrorBadRequest(c, "login_challenge is required")
	}
	if !isHydraChallenge(challenge) {
		return harukiAPIHelper.ErrorBadRequest(c, "login_challenge is invalid")
	}
	loginReq, err := getGenericHydraLoginRequest(c.Context(), l.hydra, challenge)
	if err != nil {
		return respondHydraError(c, err, failed)
	}
	transaction, err := l.open(c, challenge, func() (idp.Account, error) { return l.browserAccount(c) })
	if err != nil {
		return respondHydraError(c, err, failed)
	}

	answer := &loginRequestAnswer{hydraLoginRequestResponse: loginReq}
	demand := parseLoginDemand(loginReq.RequestURL)
	switch {
	case transaction.Answered || transaction.Failed:
		answer.RedirectTo = loginReq.RequestURL
	case demand.none && transaction.Original == idp.Account{}:
		// The client wants an answer without any page.
		redirect, err := l.answer(c.Context(), loginReq, transaction, func(ctx context.Context) (*hydraRedirectResponse, error) {
			return rejectHydraLogin(ctx, l.hydra, challenge, "login_required", "nobody is signed in", fiber.StatusBadRequest)
		})
		if err != nil {
			return respondHydraError(c, err, failed)
		}
		answer.RedirectTo = redirect.RedirectTo
	case demand.fresh():
		notBefore := demand.notBefore(startOf(transaction), l.now()).UTC()
		answer.FreshLoginRequired, answer.FreshLoginAfter = true, &notBefore
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "ok", answer)
}

// handleAccept is POST /api/oauth2/login/accept.
func (l *loginTransactions) handleAccept(c fiber.Ctx) error {
	subject, err := CurrentHydraSubject(c)
	if err != nil {
		return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
	}
	var payload hydraLoginAcceptPayload
	if err := bindBodyIfPresent(c, &payload); err != nil {
		return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
	}
	challenge := normalizeChallenge(payload.LoginChallenge, c.Query("login_challenge"))
	if challenge == "" {
		return harukiAPIHelper.ErrorBadRequest(c, "loginChallenge is required")
	}
	if !isHydraChallenge(challenge) {
		return harukiAPIHelper.ErrorBadRequest(c, "loginChallenge is invalid")
	}
	ctx := c.Context()
	loginReq, err := getGenericHydraLoginRequest(ctx, l.hydra, challenge)
	if err != nil {
		return respondHydraError(c, err, "failed to query login request")
	}

	account := signedInAccount(c)
	transaction, err := l.open(c, challenge, func() (idp.Account, error) { return account, nil })
	if err != nil {
		return respondHydraError(c, err, loginAcceptFailed)
	}
	if transaction.Answered || transaction.Failed {
		return respondLoginRestarted(c, loginReq)
	}
	session, err := l.sessions.ActiveKratosSession(ctx, account.IdentityID, account.SessionID)
	if err != nil {
		return respondHydraError(c, l.unavailable(err), loginAcceptFailed)
	}

	secondFactor, err := l.usedSecondFactor(ctx, session)
	if err != nil {
		return respondHydraError(c, l.unavailable(err), loginAcceptFailed)
	}
	demand := parseLoginDemand(loginReq.RequestURL)
	step, err := l.missingStep(ctx, transaction, demand, session, secondFactor)
	if err != nil {
		return respondHydraError(c, l.unavailable(err), loginAcceptFailed)
	}
	if step != loginStepNone {
		return l.respondStep(c, loginReq, challenge, transaction, demand, account, step)
	}

	if err := l.leaveSession(ctx, transaction.Original, account); err != nil {
		return respondHydraError(c, l.unavailable(err), loginAcceptFailed)
	}
	if loginReq.Skip && loginReq.Subject != "" && loginReq.Subject != subject && loginReq.SessionID != "" {
		return l.restartForAccount(c, loginReq, transaction, account)
	}
	if loginReq.SessionID != "" {
		if err := l.linkHydraSession(ctx, loginReq.SessionID, account); err != nil {
			return respondHydraError(c, l.unavailable(err), loginAcceptFailed)
		}
	}
	body := l.acceptBody(subject, payload, session, secondFactor)
	firstParty, err := l.firstParty.has(ctx, loginReq.Client.ClientID)
	if err != nil {
		return respondHydraError(c, err, loginAcceptFailed)
	}
	if firstParty {
		facts, err := l.signInFacts(ctx, transaction.ID, session, secondFactor)
		if err != nil {
			return respondHydraError(c, l.unavailable(err), loginAcceptFailed)
		}
		// Hydra hands it back with the consent request that follows.
		body["context"] = map[string]any{signInClaim: facts}
	}
	redirect, err := l.answer(ctx, loginReq, transaction, func(ctx context.Context) (*hydraRedirectResponse, error) {
		return acceptHydraLogin(ctx, l.hydra, challenge, body)
	})
	if err != nil {
		return respondHydraError(c, err, loginAcceptFailed)
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "login accepted", redirect)
}

// respondStep answers an accept that is still missing a step.
func (l *loginTransactions) respondStep(c fiber.Ctx, loginReq *hydraLoginRequestResponse, challenge string, transaction idp.Transaction, demand loginDemand, account idp.Account, step loginStep) error {
	ctx := c.Context()
	if demand.none {
		redirect, err := l.answer(ctx, loginReq, transaction, func(ctx context.Context) (*hydraRedirectResponse, error) {
			return rejectHydraLogin(ctx, l.hydra, challenge, "login_required", "the user has to sign in again", fiber.StatusBadRequest)
		})
		if err != nil {
			return respondHydraError(c, err, loginAcceptFailed)
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "login required", redirect)
	}
	if step == loginStepSecondFactor {
		// The level of the session does not tell: it stays when the user removes
		// the second factor, and Kratos would show a form without a field.
		hasOne, err := l.sessions.KratosIdentityHasSecondFactor(ctx, account.IdentityID)
		if err != nil {
			return respondHydraError(c, l.unavailable(err), loginAcceptFailed)
		}
		if !hasOne {
			// Not an answer: the user may still cancel, and Hydra is then told.
			if err := l.store.Fail(ctx, transaction.ID); err != nil {
				return respondHydraError(c, l.unavailable(err), loginAcceptFailed)
			}
			return respondHydraError(c, errSecondFactorSetupRequired, loginAcceptFailed)
		}
	}
	harukiLogger.Infof("OAuth2 login needs another step: client=%s step=%s", loginReq.Client.ClientID, step)
	return harukiAPIHelper.Responses.SuccessResponse(c, "please sign in again to continue", &loginStepRequired{
		hydraRedirectResponse: hydraRedirectResponse{RedirectTo: l.signInURL(step, challenge)},
		Code:                  oauth2CodeLoginStepRequired,
		Step:                  step,
	})
}

// open returns the transaction of a challenge. The first call begins it, for the
// browser that sent it and with the account that signedIn finds.
func (l *loginTransactions) open(c fiber.Ctx, challenge string, signedIn func() (idp.Account, error)) (idp.Transaction, error) {
	browser := c.Cookies(loginTransactionCookie)
	unknown := browser == ""
	if unknown {
		browser = rand.Text()
	}
	id, browserHash := idp.TransactionID(challenge), idp.Hash(browser)
	transaction, found, err := l.store.Transaction(c.Context(), id)
	if err != nil {
		return idp.Transaction{}, l.unavailable(err)
	}
	if !found {
		account, err := signedIn()
		if err != nil {
			return idp.Transaction{}, l.unavailable(err)
		}
		transaction, err = l.store.Begin(c.Context(), idp.Transaction{ID: id, BrowserHash: browserHash, StartedAt: l.now(), Original: account})
		if err != nil {
			return idp.Transaction{}, l.unavailable(err)
		}
	}
	if subtle.ConstantTimeCompare([]byte(transaction.BrowserHash), []byte(browserHash)) != 1 {
		account, err := signedIn()
		if err != nil {
			return idp.Transaction{}, l.unavailable(err)
		}
		if !l.sameBrowser(transaction, account) {
			return idp.Transaction{}, errLoginOtherBrowser
		}
		if err := l.store.Rebind(c.Context(), id, browserHash); err != nil {
			return idp.Transaction{}, l.unavailable(err)
		}
	}
	// Renewed every time, so that it outlives the transactions of this browser.
	c.Cookie(&fiber.Cookie{
		Name: loginTransactionCookie, Value: browser, Path: "/", MaxAge: int(idp.TransactionTTL / time.Second),
		Secure: true, HTTPOnly: true, SameSite: fiber.CookieSameSiteLaxMode,
	})
	return transaction, nil
}

// sameBrowser tells whether a request with another cookie than its transaction,
// or with none, still comes from the browser that began it. The answer that set
// the cookie may have been lost, or another page's answer may have replaced it.
// The Kratos session of the start proves the browser. Without one there is no
// proof, so a signed-out browser only gets a short time.
func (l *loginTransactions) sameBrowser(transaction idp.Transaction, signedIn idp.Account) bool {
	if signedIn != transaction.Original {
		return false
	}
	return signedIn != idp.Account{} || l.now().Sub(transaction.StartedAt) < lostAnswerGrace
}

// answer gives Hydra the answer to a transaction, or starts the request over
// when it has one already. Hydra does not see to that itself.
func (l *loginTransactions) answer(ctx context.Context, loginReq *hydraLoginRequestResponse, transaction idp.Transaction, send func(context.Context) (*hydraRedirectResponse, error)) (*hydraRedirectResponse, error) {
	first, err := l.store.Answer(ctx, transaction.ID)
	if err != nil {
		return nil, l.unavailable(err)
	}
	if !first {
		return &hydraRedirectResponse{RedirectTo: loginReq.RequestURL}, nil
	}
	redirect, err := send(ctx)
	if err != nil {
		// Hydra may have taken all the time that the request had.
		cleanup, cancel := harukiAPIHelper.CleanupContext(ctx)
		defer cancel()
		if reopenErr := l.store.Reopen(cleanup, transaction.ID); reopenErr != nil {
			harukiLogger.Errorf("OAuth2 login: %v", reopenErr)
		}
		return nil, err
	}
	return redirect, nil
}

// reject answers a request the user cancelled, under the same rules as an
// accept. Only the store is not needed for it: when that does not answer, the
// reject is sent without a look at the transaction.
func (l *loginTransactions) reject(c fiber.Ctx, loginReq *hydraLoginRequestResponse, challenge string, send func(context.Context) (*hydraRedirectResponse, error)) (redirect *hydraRedirectResponse, err error) {
	transaction, err := l.open(c, challenge, func() (idp.Account, error) { return signedInAccount(c), nil })
	if err == nil {
		redirect, err = l.answer(c.Context(), loginReq, transaction, send)
	}
	if errors.Is(err, errLoginStateUnavailable) {
		return send(c.Context())
	}
	return redirect, err
}

// missingStep returns what the request demands and the user has not done.
func (l *loginTransactions) missingStep(ctx context.Context, transaction idp.Transaction, demand loginDemand, session harukiAPIHelper.KratosSession, secondFactor bool) (loginStep, error) {
	if demand.login {
		signedIn, err := l.store.SignedInFor(ctx, transaction.ID, loginSession(session))
		if err != nil {
			return loginStepNone, err
		}
		if !signedIn {
			if session.AuthenticatedAt.After(transaction.StartedAt) {
				harukiLogger.Warnf("OAuth2 login: a sign-in after the start of the request was not reported for it; if this repeats, check the Kratos login hook")
			}
			return loginStepReauthenticate, nil
		}
	}
	if demand.maxAge != nil && session.AuthenticatedAt.Before(demand.notBefore(startOf(transaction), l.now())) {
		return loginStepReauthenticate, nil
	}
	if demand.secondFactor && !secondFactor {
		return loginStepSecondFactor, nil
	}
	return loginStepNone, nil
}

// usedSecondFactor tells whether a second factor was presented in the session
// lately. The level of the session alone does not tell when.
func (l *loginTransactions) usedSecondFactor(ctx context.Context, session harukiAPIHelper.KratosSession) (bool, error) {
	if session.AssuranceLevel != idp.SecondFactor {
		return false, nil
	}
	at, err := l.store.SecondFactorAt(ctx, session.ID)
	return err == nil && l.now().Sub(at) < secondFactorMaxAge, err
}

// signInURL starts the missing step at Kratos, which returns to the login page.
// The challenge in the address is what makes the hook count it for the request.
func (l *loginTransactions) signInURL(step loginStep, challenge string) string {
	query := url.Values{
		"refresh":   {"true"},
		"return_to": {l.loginPage + "?" + url.Values{"login_challenge": {challenge}}.Encode()},
	}
	if step == loginStepSecondFactor {
		query.Set("aal", idp.SecondFactor)
	}
	return l.kratosURL + "/self-service/login/browser?" + query.Encode()
}

// leaveSession ends a session this browser had before, unless it still has it. A
// user who signs in again with a social account gets a new session, and Kratos
// keeps the old one: the applications then belong to the new.
func (l *loginTransactions) leaveSession(ctx context.Context, original, current idp.Account) error {
	if original.IdentityID != current.IdentityID {
		return l.endOtherAccount(ctx, original, current)
	}
	if original.SessionID == "" || original.SessionID == current.SessionID {
		return nil
	}
	// The links tell a second attempt which session to end, so they move last.
	if err := l.revokeKratosSession(ctx, original.SessionID); err != nil {
		return err
	}
	return l.store.MoveHydraSessions(ctx, original.SessionID, current)
}

// linkHydraSession notes that the login Hydra remembers in this browser came from
// the account's session. When it came from another one of the same user, that was
// replaced before the request, for example in the account settings.
func (l *loginTransactions) linkHydraSession(ctx context.Context, sid string, account idp.Account) error {
	before, err := l.store.HydraSession(ctx, sid)
	if err != nil {
		return err
	}
	if before.IdentityID == account.IdentityID {
		if err := l.leaveSession(ctx, before, account); err != nil {
			return err
		}
	}
	return l.store.LinkHydraSession(ctx, sid, account)
}

func (l *loginTransactions) revokeKratosSession(ctx context.Context, sessionID string) error {
	if err := l.sessions.RevokeKratosSessionByID(ctx, sessionID); err != nil && !harukiAPIHelper.IsKratosSessionNotFoundError(err) {
		return err
	}
	return nil
}

// endOtherAccount signs another user out who was signed in in this browser: out
// of every application that login was used for, and out of Kratos.
func (l *loginTransactions) endOtherAccount(ctx context.Context, other, current idp.Account) error {
	if other.SessionID == "" || other.IdentityID == current.IdentityID {
		return nil
	}
	sids, err := l.store.HydraSessions(ctx, other.SessionID)
	if err != nil {
		return err
	}
	for _, sid := range sids {
		if err := endHydraLoginSession(ctx, l.hydra, sid); err != nil && !IsHydraNotFoundError(err) {
			return err
		}
	}
	if err := l.revokeKratosSession(ctx, other.SessionID); err != nil {
		return err
	}
	// Only now, so that a second attempt finds what the first one left.
	for _, sid := range sids {
		if err := l.store.ForgetHydraSession(ctx, sid); err != nil {
			return err
		}
	}
	return nil
}

// restartForAccount answers an accept by somebody else than the user Hydra
// remembers in this browser, as restartHydraLogin does, and ends the other
// user's login everywhere if it is known where it came from.
func (l *loginTransactions) restartForAccount(c fiber.Ctx, loginReq *hydraLoginRequestResponse, transaction idp.Transaction, account idp.Account) error {
	remembered, err := l.store.HydraSession(c.Context(), loginReq.SessionID)
	if err == nil {
		err = l.endOtherAccount(c.Context(), remembered, account)
	}
	if err == nil {
		if err = endHydraLoginSession(c.Context(), l.hydra, loginReq.SessionID); IsHydraNotFoundError(err) {
			err = nil // It was one of the ended ones.
		}
	}
	if err == nil {
		_, err = l.store.Answer(c.Context(), transaction.ID)
	}
	if err != nil {
		return respondHydraError(c, l.unavailable(err), loginAcceptFailed)
	}
	return respondLoginRestarted(c, loginReq)
}

func (l *loginTransactions) acceptBody(subject string, payload hydraLoginAcceptPayload, session harukiAPIHelper.KratosSession, secondFactor bool) map[string]any {
	// Hydra must not remember the login for longer than Kratos does. Zero would
	// mean Hydra's own limit.
	remember, rememberFor := payload.Remember || l.remember, max(int64(session.ExpiresAt.Sub(l.now())/time.Second), 1)
	if !l.remember && payload.RememberFor > 0 {
		rememberFor = min(rememberFor, payload.RememberFor)
	}
	return map[string]any{"subject": subject, "remember": remember, "remember_for": rememberFor, "acr": assuranceLevel(secondFactor)}
}

func (l *loginTransactions) unavailable(err error) error {
	harukiLogger.Errorf("OAuth2 login: %v", err)
	return errLoginStateUnavailable
}

// startOf is the start of a transaction in whole seconds, rounded down, as
// Hydra's own requested_at.
func startOf(transaction idp.Transaction) time.Time {
	return transaction.StartedAt.Truncate(time.Second)
}
