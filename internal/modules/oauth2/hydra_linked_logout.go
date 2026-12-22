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
// not to end a session somewhere else.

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
	skip, err := l.logoutNeedsNoQuestion(c, request)
	if err != nil {
		harukiLogger.Warnf("OAuth2 logout: the user is asked because a check failed: %v", err)
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "ok", &linkedLogoutRequest{hydraLogoutRequestResponse: request, Skip: skip})
}

// logoutNeedsNoQuestion tells whether one of our own applications started the
// logout, and did so for the user of this browser. Hydra does not check the
// latter: a link made with somebody else's ID token leads here as well.
func (l *loginTransactions) logoutNeedsNoQuestion(c fiber.Ctx, request *hydraLogoutRequestResponse) (bool, error) {
	if request.Client == nil || request.SessionID == "" {
		return false, nil
	}
	if firstParty, err := l.firstParty.has(c.Context(), request.Client.ClientID); err != nil || !firstParty {
		return false, err
	}
	linked, err := l.store.HydraSession(c.Context(), request.SessionID)
	if err != nil || linked.SessionID == "" {
		return false, err
	}
	account, err := l.browserAccount(c)
	return err == nil && account == linked, err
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
	// First, because the rest cannot be tried again once the session is gone.
	redirect, err := acceptHydraLogout(c.Context(), l.hydra, challenge)
	if err != nil {
		return respondHydraError(c, err, "failed to accept logout request")
	}
	answer := &linkedLogoutAnswer{hydraRedirectResponse: *redirect}
	if err := l.endBrowserSession(c, request.SessionID); err != nil {
		harukiLogger.Errorf("OAuth2 logout is incomplete: %v", err)
		answer.Incomplete = true
	}
	return harukiAPIHelper.Responses.SuccessResponse(c, "logout accepted", answer)
}

// endBrowserSession signs this browser out of the account and out of the
// applications, but for the login that Hydra ends itself when the browser gets
// back to it: Hydra needs that one to notify applications through the browser.
func (l *loginTransactions) endBrowserSession(c fiber.Ctx, endedByHydra string) error {
	account, err := l.browserAccount(c)
	if err != nil {
		return err
	}
	if account.SessionID == "" {
		return l.endUnnamedSession(c, endedByHydra)
	}
	// Whatever becomes of the applications, nobody else at this browser may find
	// the account signed in.
	return errors.Join(l.endLoginsOfSession(c.Context(), account.SessionID, endedByHydra), l.revokeKratosSession(c.Context(), account.SessionID))
}

// endUnnamedSession is endBrowserSession for a browser whose session Kratos does
// not name. Mostly there is none any more, for example because an earlier attempt
// ended it. Or the user has set up a second factor somewhere else and not used it
// here: Kratos then ends the session, but does not say which one that was.
//
// The login of the request tells where to look for the other logins. As it may
// be somebody else's, they only end when the session they came from is over.
func (l *loginTransactions) endUnnamedSession(c fiber.Ctx, endedByHydra string) error {
	ctx, cookie := c.Context(), c.Cookies(l.sessions.KratosSessionCookie)
	linked, wasOver, err := l.sessionOfLogin(ctx, endedByHydra)
	ended, endErr := l.sessions.EndBrowserKratosSession(ctx, cookie)
	if err := errors.Join(err, endErr); err != nil {
		return err
	}
	over := wasOver
	if ended && !wasOver {
		if over, err = l.sessions.KratosSessionOver(ctx, linked.IdentityID, linked.SessionID); err != nil {
			return err
		}
	}
	if ended && (wasOver || !over) {
		return errors.New("the session of the browser has ended, but it is not known which logins came from it")
	}
	if linked.SessionID == "" || !over {
		return nil
	}
	return l.endLoginsOfSession(ctx, linked.SessionID, endedByHydra)
}

// sessionOfLogin returns the account session that a login at Hydra came from and
// whether that is over, as one that is not known is.
func (l *loginTransactions) sessionOfLogin(ctx context.Context, sid string) (account idp.Account, over bool, err error) {
	account, err = l.store.HydraSession(ctx, sid)
	if err != nil || account.SessionID == "" {
		return account, true, err
	}
	over, err = l.sessions.KratosSessionOver(ctx, account.IdentityID, account.SessionID)
	return account, over, err
}

func (l *loginTransactions) browserAccount(c fiber.Ctx) (idp.Account, error) {
	identityID, sessionID, err := l.sessions.BrowserKratosSession(c.Context(), c.Cookies(l.sessions.KratosSessionCookie))
	return idp.Account{IdentityID: identityID, SessionID: sessionID}, err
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
