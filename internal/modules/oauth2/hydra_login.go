package oauth2

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

func handleHydraGetLoginRequest(hydraConfig *harukiOAuth2.HydraConfig, freshness loginFreshness) fiber.Handler {
	return func(c fiber.Ctx) error {
		challenge := strings.TrimSpace(c.Query("login_challenge"))
		if challenge == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "login_challenge is required")
		}
		resp, err := getGenericHydraLoginRequest(c.Context(), hydraConfig, challenge)
		if err != nil {
			return respondHydraError(c, err, "failed to query login request")
		}
		answer, err := freshness.answer(c.Context(), challenge, resp)
		if err != nil {
			return respondHydraError(c, err, "failed to query login request")
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "ok", answer)
	}
}

func handleHydraAcceptLogin(hydraConfig *harukiOAuth2.HydraConfig, freshness loginFreshness, rememberSession bool) fiber.Handler {
	return func(c fiber.Ctx) error {
		hydraSubject, err := CurrentHydraSubject(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}

		var payload hydraLoginAcceptPayload
		if err := bindBodyIfPresent(c, &payload); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
		}
		payload.LoginChallenge = normalizeChallenge(payload.LoginChallenge, c.Query("login_challenge"))
		if payload.LoginChallenge == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "loginChallenge is required")
		}
		loginReq, err := getGenericHydraLoginRequest(c.Context(), hydraConfig, payload.LoginChallenge)
		if err != nil {
			return respondHydraError(c, err, "failed to query login request")
		}
		if loginReq.Skip && loginReq.Subject != "" && loginReq.Subject != hydraSubject && loginReq.SessionID != "" {
			return restartHydraLogin(c, hydraConfig, loginReq)
		}
		if demand := freshness.demandOf(loginReq); demand.fresh() {
			notBefore, ok, err := freshness.check(c, payload.LoginChallenge, demand)
			switch {
			case err != nil:
				return respondHydraError(c, err, "failed to accept login request")
			case !ok && demand.none:
				// The client wants an answer without any page.
				redirect, err := rejectHydraLogin(c.Context(), hydraConfig, payload.LoginChallenge, "login_required", "the sign-in is older than max_age", fiber.StatusBadRequest)
				if err != nil {
					return respondHydraError(c, err, "failed to reject login request")
				}
				return harukiAPIHelper.Responses.SuccessResponse(c, "login required", redirect)
			case !ok:
				harukiLogger.Infof("OAuth2 login needs a fresh sign-in: client=%s", loginReq.Client.ClientID)
				return respondFreshLoginRequired(c, notBefore)
			}
		}
		if payload.RememberFor < 0 {
			payload.RememberFor = 0
		}
		if rememberSession {
			payload.Remember, payload.RememberFor = true, 0
		}

		// No acr, whatever the browser sent: see hydraLoginAcceptPayload.
		requestBody := map[string]any{
			"subject":      hydraSubject,
			"remember":     payload.Remember,
			"remember_for": payload.RememberFor,
		}

		redirect, err := acceptHydraLogin(c.Context(), hydraConfig, payload.LoginChallenge, requestBody)
		if err != nil {
			return respondHydraError(c, err, "failed to accept login request")
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "login accepted", redirect)
	}
}

// restartHydraLogin answers an accept by somebody else than the user Hydra
// remembers in this browser: it ends that login session and starts the request
// over, which then carries no user. Left to itself, Hydra would restart it with
// prompt=login, a demand the client never made.
func restartHydraLogin(c fiber.Ctx, hydraConfig *harukiOAuth2.HydraConfig, loginReq *hydraLoginRequestResponse) error {
	if err := endHydraLoginSession(c.Context(), hydraConfig, loginReq.SessionID); err != nil {
		return respondHydraError(c, err, "failed to accept login request")
	}
	return respondLoginRestarted(c, loginReq)
}

func endHydraLoginSession(ctx context.Context, hydraConfig *harukiOAuth2.HydraConfig, sid string) error {
	_, err := sendHydraAdminRequest(ctx, hydraConfig, http.MethodDelete, "/admin/oauth2/auth/sessions/login", url.Values{"sid": {sid}}, nil)
	return err
}

func acceptHydraLogin(ctx context.Context, hydraConfig *harukiOAuth2.HydraConfig, challenge string, body map[string]any) (*hydraRedirectResponse, error) {
	return sendHydraAdminJSON(ctx, hydraConfig, http.MethodPut, "/admin/oauth2/auth/requests/login/accept", url.Values{"login_challenge": {challenge}}, body)
}

func rejectHydraLogin(ctx context.Context, hydraConfig *harukiOAuth2.HydraConfig, challenge, code, description string, status int) (*hydraRedirectResponse, error) {
	return sendHydraAdminJSON(ctx, hydraConfig, http.MethodPut, "/admin/oauth2/auth/requests/login/reject", url.Values{"login_challenge": {challenge}}, map[string]any{
		"error":             code,
		"error_description": description,
		"status_code":       status,
	})
}

func respondLoginRestarted(c fiber.Ctx, loginReq *hydraLoginRequestResponse) error {
	return harukiAPIHelper.Responses.SuccessResponse(c, "login restarted", &hydraRedirectResponse{RedirectTo: loginReq.RequestURL})
}

func handleHydraRejectLogin(hydraConfig *harukiOAuth2.HydraConfig, transactions *loginTransactions) fiber.Handler {
	return func(c fiber.Ctx) error {
		var payload hydraLoginRejectPayload
		if err := bindBodyIfPresent(c, &payload); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
		}
		payload.LoginChallenge = normalizeChallenge(payload.LoginChallenge, c.Query("login_challenge"))
		if payload.LoginChallenge == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "loginChallenge is required")
		}
		if transactions != nil && !isHydraChallenge(payload.LoginChallenge) {
			return harukiAPIHelper.ErrorBadRequest(c, "loginChallenge is invalid")
		}
		loginReq, err := getGenericHydraLoginRequest(c.Context(), hydraConfig, payload.LoginChallenge)
		if err != nil {
			return respondHydraError(c, err, "failed to query login request")
		}
		if payload.Error == "" {
			payload.Error = "access_denied"
		}
		if payload.ErrorDescription == "" {
			payload.ErrorDescription = "user denied the login request"
		}
		if payload.StatusCode <= 0 {
			payload.StatusCode = fiber.StatusForbidden
		}

		send := func(ctx context.Context) (*hydraRedirectResponse, error) {
			return rejectHydraLogin(ctx, hydraConfig, payload.LoginChallenge, payload.Error, payload.ErrorDescription, payload.StatusCode)
		}
		var redirect *hydraRedirectResponse
		if transactions != nil {
			redirect, err = transactions.reject(c, loginReq, payload.LoginChallenge, send)
		} else {
			redirect, err = send(c.Context())
		}
		if err != nil {
			return respondHydraError(c, err, "failed to reject login request")
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "login rejected", redirect)
	}
}
