package oauth2

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/idp"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// With linked logout, a logout that an application starts ends the account
// session of the browser too, and with it every login of an application that
// came from that session. Hydra on its own ends the one login that the logout
// request names, and Kratos hears nothing of it.
//
// Which account session that is, the browser's own cookie says. The request can
// be made with an ID token of anybody, which is reason enough to ask first, but
// not to end somebody else's session.

// linkedLogoutRequest is updatedData of GET /api/oauth2/logout.
type linkedLogoutRequest struct {
	*hydraLogoutRequestResponse
	// Skip says that the page may accept without asking the user.
	Skip bool `json:"skip"`
}

// linkedLogoutAnswer is updatedData of POST /api/oauth2/logout/accept.
type linkedLogoutAnswer struct {
	hydraRedirectResponse
	// Incomplete says that the account or another application may still be
	// signed in: a service did not answer, or did not say whose session ended.
	Incomplete bool `json:"incomplete,omitzero"`
}

// handleGetLogout is GET /api/oauth2/logout.
func (l *loginTransactions) handleGetLogout(c fiber.Ctx) error {
	c.Set(fiber.HeaderCacheControl, "no-store")
	challenge := strings.TrimSpace(c.Query("logout_challenge"))
	if challenge == "" {
		return harukiAPIHelper.ErrorBadRequest(c, "logout_challenge is required")
	}
	request, err := getHydraLogoutRequest(c.Context(), l.hydra, challenge)
	if err != nil {
		return respondHydraError(c, err, "failed to query logout request")
	}
	skip, err := l.logoutNeedsNoQuestion(c, challenge, request)
	if err != nil {
		harukiLogger.Warnf("OAuth2 logout: the user is asked because a check failed: %v", err)
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "ok", &linkedLogoutRequest{hydraLogoutRequestResponse: request, Skip: skip})
}

// logoutNeedsNoQuestion tells whether one of our own applications started the
// logout, and did so for the user of this browser. Hydra does not check the
// latter: a link made with somebody else's ID token leads here as well. It also
// notes who that user is.
func (l *loginTransactions) logoutNeedsNoQuestion(c fiber.Ctx, challenge string, request *hydraLogoutRequestResponse) (bool, error) {
	browser, err := l.browserSession(c)
	if err != nil {
		return false, err
	}
	linked, err := l.store.HydraSession(c.Context(), request.SessionID)
	if err != nil {
		return false, err
	}
	if _, err := l.logoutSession(c.Context(), challenge, browser, linked); err != nil {
		return false, err
	}
	if request.Client == nil || browser.SessionID == "" || browser.Account != linked {
		return false, nil
	}
	return l.firstParty.has(c.Context(), request.Client.ClientID)
}

// handleAcceptLogout is POST /api/oauth2/logout/accept.
func (l *loginTransactions) handleAcceptLogout(c fiber.Ctx) error {
	// Unlike Hydra's part, ending the account session rests on a cookie that the
	// browser also sends when a page of another site makes the request.
	if problem := l.sessions.CheckBrowserMutation(c); problem != nil {
		return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, problem.Code, problem.Message, nil)
	}
	var payload hydraLogoutPayload
	if err := bindBodyIfPresent(c, &payload); err != nil {
		return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
	}
	challenge := normalizeChallenge(payload.LogoutChallenge, c.Query("logout_challenge"))
	if challenge == "" {
		return harukiAPIHelper.ErrorBadRequest(c, "logoutChallenge is required")
	}
	request, err := getHydraLogoutRequest(c.Context(), l.hydra, challenge)
	if err != nil {
		return respondHydraError(c, err, "failed to query logout request")
	}
	// First: while Hydra is not available nothing changes, and the user can retry.
	redirect, err := acceptHydraLogout(c.Context(), l.hydra, challenge)
	if err != nil {
		return respondHydraError(c, err, "failed to accept logout request")
	}
	answer := &linkedLogoutAnswer{hydraRedirectResponse: *redirect}
	if err := l.endBrowserSession(c, challenge, request.SessionID); err != nil {
		harukiLogger.Errorf("OAuth2 logout is incomplete: %v", err)
		answer.Incomplete = true
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "logout accepted", answer)
}

// endBrowserSession signs this browser out of the account and out of the
// applications, but for the login that Hydra ends itself when the browser gets
// back to it: Hydra needs that one to notify applications through the browser.
// It goes as far as it can and returns what may be left.
func (l *loginTransactions) endBrowserSession(c fiber.Ctx, challenge, endedByHydra string) error {
	ctx := c.Context()
	browser, err := l.browserSession(c)
	if err != nil {
		return err
	}
	linked, linkedErr := l.store.HydraSession(ctx, endedByHydra)
	session, sessionErr := l.logoutSession(ctx, challenge, browser, linked)
	// Whatever becomes of the applications, nobody else at this browser may find
	// the account signed in.
	var endErr error
	switch {
	case browser.Unnamed:
		endErr = l.sessions.EndBrowserKratosSession(ctx, c.Cookies(l.sessions.KratosSessionCookie))
	case browser.SessionID != "":
		endErr = l.revokeKratosSession(ctx, browser.SessionID)
	}
	err = errors.Join(linkedErr, sessionErr, endErr)
	switch {
	case browser.SessionID != "":
	case session.SessionID != "":
		// Not from the cookie of this request, so only what is over counts.
		if over, overErr := l.kratosSessionOver(ctx, session.Account); overErr != nil || !over {
			return errors.Join(err, overErr, errors.New("the session last seen in this browser may still be active"))
		}
	case session.Unnamed:
		err = errors.Join(err, errors.New("the session of the browser has ended, but it is not known which logins came from it"))
	}
	return errors.Join(err, l.endLoginsOfSession(ctx, session.SessionID, endedByHydra), l.endSessionOfLogin(ctx, linked, session.Account, endedByHydra))
}

// logoutSession returns the account session a logout request is about, and notes
// it: the one the browser has or, when it has none any more, the last one it had
// with this request. The page may have signed out at Kratos before it accepts,
// and it repeats an accept whose answer was lost or incomplete.
func (l *loginTransactions) logoutSession(ctx context.Context, challenge string, browser idp.LogoutSession, linked idp.Account) (idp.LogoutSession, error) {
	id := idp.Hash(challenge)
	if browser.SessionID != "" {
		return browser, l.store.RememberLogoutSession(ctx, id, browser)
	}
	before, err := l.store.LogoutSession(ctx, id)
	if err != nil || !browser.Unnamed {
		return before, err
	}
	// The likely one is what the browser had before or what the application's
	// login came from. It is the one if it is over once the browser's has ended.
	browser.Account = before.Account
	if browser.SessionID == "" {
		var over bool
		if over, err = l.kratosSessionOver(ctx, linked); err == nil && !over {
			browser.Account = linked
		}
	}
	return browser, errors.Join(err, l.store.RememberLogoutSession(ctx, id, browser))
}

// endSessionOfLogin ends what else came from the account session of the
// application's login, when that is not the session of the browser. It may be an
// earlier one of the same user: that ends too, as a new sign-in with a social
// account leaves the old session active. Or it is somebody else's, and only the
// remains of one that is over end.
func (l *loginTransactions) endSessionOfLogin(ctx context.Context, linked, browser idp.Account, endedByHydra string) error {
	switch {
	case linked.SessionID == "" || linked == browser:
		return nil
	case linked.IdentityID == browser.IdentityID:
		return errors.Join(l.endLoginsOfSession(ctx, linked.SessionID, endedByHydra), l.revokeKratosSession(ctx, linked.SessionID))
	}
	over, err := l.kratosSessionOver(ctx, linked)
	switch {
	case err != nil:
		return err
	case over:
		return l.endLoginsOfSession(ctx, linked.SessionID, endedByHydra)
	case browser.SessionID == "":
		return errors.New("nobody is signed in in this browser, but the session of the application's login is still active")
	}
	return nil
}

func (l *loginTransactions) kratosSessionOver(ctx context.Context, account idp.Account) (bool, error) {
	return l.sessions.KratosSessionOver(ctx, account.IdentityID, account.SessionID)
}

// browserSession asks Kratos whose session the browser has.
func (l *loginTransactions) browserSession(c fiber.Ctx) (idp.LogoutSession, error) {
	session, err := l.sessions.BrowserKratosSession(c.Context(), c.Cookies(l.sessions.KratosSessionCookie))
	return idp.LogoutSession{Account: idp.Account{IdentityID: session.IdentityID, SessionID: session.SessionID}, Unnamed: session.Unnamed}, err
}

// browserAccount is browserSession for the login page. A session without its
// second factor is nobody's there.
func (l *loginTransactions) browserAccount(c fiber.Ctx) (idp.Account, error) {
	session, err := l.browserSession(c)
	return session.Account, err
}

// endLoginsOfSession ends the logins at Hydra that came from a Kratos session,
// but for one.
func (l *loginTransactions) endLoginsOfSession(ctx context.Context, sessionID, except string) error {
	sids, err := l.store.HydraSessions(ctx, sessionID)
	if err != nil {
		return err
	}
	return endHydraSessions(ctx, l.hydra, l.store, slices.DeleteFunc(sids, func(sid string) bool { return sid == except }))
}

// endLoginsTimeout bounds endHydraSessions as a whole, so that a Hydra that does
// not answer costs its timeout once and not for every login.
const endLoginsTimeout = 10 * time.Second

// endHydraSessions ends login sessions of Hydra, which then notifies the
// applications that were used with them. One that fails does not hold up the
// others, and only what has ended is forgotten: the next attempt finds the rest.
func endHydraSessions(ctx context.Context, hydraConfig *harukiOAuth2.HydraConfig, store *idp.Store, sids []string) error {
	ctx, cancel := context.WithTimeout(ctx, endLoginsTimeout)
	defer cancel()
	var firstErr error
	failed := 0
	for _, sid := range sids {
		err := endHydraLoginSession(ctx, hydraConfig, sid)
		if err == nil || IsHydraNotFoundError(err) {
			err = store.ForgetHydraSession(ctx, sid)
		}
		if err != nil {
			failed++
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d application logins remain: %w", failed, len(sids), firstErr)
	}
	return nil
}

// EndHydraSessionsOfIdentity returns what linked logout does after all Kratos
// sessions of a user were revoked. The callers tell the administrator that it
// failed, but not why.
func EndHydraSessionsOfIdentity(hydraConfig *harukiOAuth2.HydraConfig, store *idp.Store) func(ctx context.Context, identityID string) error {
	return func(ctx context.Context, identityID string) error {
		sids, err := store.HydraSessionsOfIdentity(ctx, identityID)
		if err == nil {
			err = endHydraSessions(ctx, hydraConfig, store, sids)
		}
		if err != nil {
			harukiLogger.Errorf("Applications may still be signed in for the identity %s, whose sessions were revoked: %v", identityID, err)
		}
		return err
	}
}
