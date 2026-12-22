package oauth2

import (
	"context"
	"errors"
	"slices"
	"strings"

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
	// signed in, because a service did not answer.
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
	if err != nil || account.SessionID == "" {
		return err
	}
	sids, err := l.store.HydraSessions(c.Context(), account.SessionID)
	if err == nil {
		err = endHydraSessions(c.Context(), l.hydra, l.store, slices.DeleteFunc(sids, func(sid string) bool { return sid == endedByHydra }))
	}
	// Whatever became of the applications, nobody else at this browser may find
	// the account signed in.
	return errors.Join(err, l.revokeKratosSession(c.Context(), account.SessionID))
}

func (l *loginTransactions) browserAccount(c fiber.Ctx) (idp.Account, error) {
	identityID, sessionID, err := l.sessions.BrowserKratosSession(c.Context(), c.Cookies(l.sessions.KratosSessionCookie))
	return idp.Account{IdentityID: identityID, SessionID: sessionID}, err
}

// endHydraSessions ends login sessions of Hydra, which then notifies the
// applications that were used with them. It stops at the first failure and
// forgets only what has ended, so that another call can go on from there.
func endHydraSessions(ctx context.Context, hydraConfig *harukiOAuth2.HydraConfig, store *idp.Store, sids []string) error {
	for _, sid := range sids {
		if err := endHydraLoginSession(ctx, hydraConfig, sid); err != nil && !IsHydraNotFoundError(err) {
			return err
		}
		if err := store.ForgetHydraSession(ctx, sid); err != nil {
			return err
		}
	}
	return nil
}

// EndHydraSessionsOfIdentity returns what linked logout does after all Kratos
// sessions of a user were revoked. The user is signed out by then, so a failure
// is only logged.
func EndHydraSessionsOfIdentity(hydraConfig *harukiOAuth2.HydraConfig, store *idp.Store) func(ctx context.Context, identityID string) {
	return func(ctx context.Context, identityID string) {
		sids, err := store.HydraSessionsOfIdentity(ctx, identityID)
		if err == nil {
			err = endHydraSessions(ctx, hydraConfig, store, sids)
		}
		if err != nil {
			harukiLogger.Errorf("Applications may still be signed in for a user whose sessions were revoked: %v", err)
		}
	}
}
