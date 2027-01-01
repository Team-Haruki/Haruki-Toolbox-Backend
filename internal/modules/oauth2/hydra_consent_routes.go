package oauth2

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

func handleHydraGetConsentRequest(hydraConfig *harukiOAuth2.HydraConfig, firstParty firstPartyClients) fiber.Handler {
	return func(c fiber.Ctx) error {
		challenge := strings.TrimSpace(c.Query("consent_challenge"))
		if challenge == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "consent_challenge is required")
		}
		resp, err := getHydraConsentRequest(c.Context(), hydraConfig, challenge)
		if err != nil {
			return respondHydraError(c, err, "failed to query consent request")
		}
		if err := ensureHydraConsentSubjectMatchesCurrentUser(c, resp); err != nil {
			return respondHydraError(c, err, "failed to validate consent request subject")
		}
		if err := ensureHydraConsentNotDeviceFlow(resp); err != nil {
			return respondHydraError(c, err, "failed to query consent request")
		}
		// The page accepts a request with skip on its own.
		if !resp.Skip && !parseLoginDemand(resp.RequestURL).consent {
			if resp.Skip, err = firstParty.has(c.Context(), resp.Client.ClientID); err != nil {
				return respondHydraError(c, err, "failed to query consent request")
			}
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "ok", resp)
	}
}

func handleHydraAcceptConsent(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig, firstParty firstPartyClients) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, err := userCoreModule.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}
		hydraSubject, err := CurrentHydraSubject(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}

		var payload hydraConsentAcceptPayload
		if err := bindBodyIfPresent(c, &payload); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
		}
		payload.ConsentChallenge = normalizeChallenge(payload.ConsentChallenge, c.Query("consent_challenge"))
		if payload.ConsentChallenge == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "consentChallenge is required")
		}

		redirect, err := acceptHydraConsent(c.Context(), apiHelper, hydraConfig, firstParty, userID, hydraSubject, userCoreModule.CurrentUserVerifiedEmail(c), payload.ConsentChallenge, payload.GrantScope, payload.GrantAccessTokenAudience, payload.Remember, payload.RememberFor)
		if err != nil {
			return respondHydraError(c, err, "failed to accept consent request")
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "consent accepted", redirect)
	}
}

func handleHydraRejectConsent(hydraConfig *harukiOAuth2.HydraConfig) fiber.Handler {
	return func(c fiber.Ctx) error {
		var payload hydraConsentRejectPayload
		if err := bindBodyIfPresent(c, &payload); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
		}
		payload.ConsentChallenge = normalizeChallenge(payload.ConsentChallenge, c.Query("consent_challenge"))
		if payload.ConsentChallenge == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "consentChallenge is required")
		}
		consentReq, err := getHydraConsentRequest(c.Context(), hydraConfig, payload.ConsentChallenge)
		if err != nil {
			return respondHydraError(c, err, "failed to query consent request")
		}
		if err := ensureHydraConsentSubjectMatchesCurrentUser(c, consentReq); err != nil {
			return respondHydraError(c, err, "failed to validate consent request subject")
		}
		if err := ensureHydraConsentNotDeviceFlow(consentReq); err != nil {
			return respondHydraError(c, err, "failed to query consent request")
		}
		if payload.Error == "" {
			payload.Error = "access_denied"
		}
		if payload.ErrorDescription == "" {
			payload.ErrorDescription = "user denied the consent request"
		}
		if payload.StatusCode <= 0 {
			payload.StatusCode = fiber.StatusForbidden
		}

		redirect, err := sendHydraAdminJSON(c.Context(), hydraConfig, http.MethodPut, "/admin/oauth2/auth/requests/consent/reject", url.Values{"consent_challenge": {payload.ConsentChallenge}}, map[string]any{
			"error":             payload.Error,
			"error_description": payload.ErrorDescription,
			"status_code":       payload.StatusCode,
		})
		if err != nil {
			return respondHydraError(c, err, "failed to reject consent request")
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "consent rejected", redirect)
	}
}

func handleHydraLegacyConsentDecision(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig, firstParty firstPartyClients) fiber.Handler {
	return func(c fiber.Ctx) error {
		userID, err := userCoreModule.CurrentUserID(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}
		hydraSubject, err := CurrentHydraSubject(c)
		if err != nil {
			return harukiAPIHelper.ErrorUnauthorized(c, "user not authenticated")
		}

		var payload hydraLegacyConsentPayload
		if err := bindBodyIfPresent(c, &payload); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request body")
		}
		payload.ConsentChallenge = normalizeChallenge(payload.ConsentChallenge, c.Query("consent_challenge"))
		if payload.ConsentChallenge == "" {
			return harukiAPIHelper.ErrorBadRequest(c, "consentChallenge is required when oauth2 is backed by hydra")
		}

		if !payload.Approved {
			consentReq, err := getHydraConsentRequest(c.Context(), hydraConfig, payload.ConsentChallenge)
			if err != nil {
				return respondHydraError(c, err, "failed to query consent request")
			}
			if err := ensureHydraConsentSubjectMatchesCurrentUser(c, consentReq); err != nil {
				return respondHydraError(c, err, "failed to validate consent request subject")
			}
			if err := ensureHydraConsentNotDeviceFlow(consentReq); err != nil {
				return respondHydraError(c, err, "failed to query consent request")
			}
			rejectResp, rejectErr := sendHydraAdminJSON(c.Context(), hydraConfig, http.MethodPut, "/admin/oauth2/auth/requests/consent/reject", url.Values{"consent_challenge": {payload.ConsentChallenge}}, map[string]any{
				"error":             "access_denied",
				"error_description": "user denied the consent request",
				"status_code":       fiber.StatusForbidden,
			})
			if rejectErr != nil {
				return respondHydraError(c, rejectErr, "failed to reject consent request")
			}
			return harukiAPIHelper.Responses.SuccessResponse(c, "consent rejected", rejectResp)
		}

		grantScope := payload.GrantScope
		if len(grantScope) == 0 && strings.TrimSpace(payload.Scope) != "" {
			grantScope = strings.Fields(payload.Scope)
		}

		redirect, acceptErr := acceptHydraConsent(c.Context(), apiHelper, hydraConfig, firstParty, userID, hydraSubject, userCoreModule.CurrentUserVerifiedEmail(c), payload.ConsentChallenge, grantScope, payload.GrantAccessTokenAudience, payload.Remember, payload.RememberFor)
		if acceptErr != nil {
			return respondHydraError(c, acceptErr, "failed to accept consent request")
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "consent accepted", redirect)
	}
}

func acceptHydraConsent(ctx context.Context, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig, firstParty firstPartyClients, userID, hydraSubject, verifiedEmail, consentChallenge string, requestedGrantScope, requestedAudience []string, remember bool, rememberFor int64) (*hydraRedirectResponse, error) {
	consentReq, err := getHydraConsentRequest(ctx, hydraConfig, consentChallenge)
	if err != nil {
		return nil, err
	}
	// The subject check comes first: a user who does not own the request gets
	// the subject mismatch and learns neither the flow type nor the client's
	// state.
	if subject := strings.TrimSpace(consentReq.Subject); subject != "" && subject != strings.TrimSpace(hydraSubject) && subject != strings.TrimSpace(userID) {
		return nil, fiber.NewError(fiber.StatusForbidden, "consent request subject does not match current user")
	}
	if err := ensureHydraConsentNotDeviceFlow(consentReq); err != nil {
		return nil, err
	}
	if err := ensureHydraConsentClientActive(ctx, hydraConfig, consentReq.Client.ClientID); err != nil {
		return nil, err
	}

	grantScope, err := normalizeGrantedValues(consentReq.RequestedScope, requestedGrantScope)
	if err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, "invalid grantScope")
	}
	audience, err := normalizeGrantedValues(consentReq.RequestedAccessTokenAudience, requestedAudience)
	if err != nil {
		return nil, fiber.NewError(fiber.StatusBadRequest, "invalid grantAccessTokenAudience")
	}

	dbUser, err := apiHelper.DBManager.DB.User.Query().Where(userSchema.IDEQ(userID)).Only(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to query user: %w", err)
	}

	if rememberFor < 0 {
		rememberFor = 0
	}
	var facts *signInFacts
	if ours, err := firstParty.has(ctx, consentReq.Client.ClientID); err != nil {
		return nil, err
	} else if ours {
		facts = consentReq.signIn
		// Without a remembered consent Hydra answers prompt=none with
		// consent_required and never asks here.
		remember, rememberFor = true, 0
	}

	body := buildHydraConsentAcceptBody(hydraConsentAcceptBodyInput{
		GrantScope:       grantScope,
		GrantAudience:    audience,
		Remember:         remember,
		RememberFor:      rememberFor,
		UserID:           dbUser.ID,
		SubjectType:      consentReq.Client.SubjectType,
		UserName:         dbUser.Name,
		UserEmail:        dbUser.Email,
		EmailVerified:    verifiedEmail != "" && strings.EqualFold(strings.TrimSpace(dbUser.Email), verifiedEmail),
		ConsentRequestID: strings.TrimSpace(consentReq.ConsentRequestID),
		GrantedAt:        time.Now(),
		SignIn:           facts,
	})
	return sendHydraAdminJSON(ctx, hydraConfig, http.MethodPut, "/admin/oauth2/auth/requests/consent/accept", url.Values{"consent_challenge": {consentChallenge}}, body)
}

// hydraConsentDeviceContext is what a device-flow approval adds to a consent
// accept. The browser consent path passes none.
type hydraConsentDeviceContext struct {
	FlowID      string
	Label       string
	LabelSource string
}

// hydraDeviceApprovedVia tags consents granted by the server-driven device
// approval chain, in context.haruki.approved_via.
const hydraDeviceApprovedVia = "device-bff/v1"

type hydraConsentAcceptBodyInput struct {
	GrantScope    []string
	GrantAudience []string
	Remember      bool
	RememberFor   int64
	UserID        string
	UserName      string
	UserEmail     string
	EmailVerified bool
	SubjectType   string
	// ConsentRequestID and GrantedAt let the token endpoint refuse this consent
	// after it was withdrawn. A device approval does not travel through the
	// browser and leaves them empty.
	ConsentRequestID string
	GrantedAt        time.Time
	// SignIn is nil unless the client is one of our own.
	SignIn *signInFacts
	// Device is nil on the browser consent path.
	Device *hydraConsentDeviceContext
}

// buildHydraConsentAcceptBody builds PUT /admin/oauth2/auth/requests/consent/accept,
// shared by the browser consent endpoints and the device approval chain. The
// browser path's session.access_token names the user and the consent, and it has
// no context; a device approval adds the flow ID and the device label to the
// access-token session (visible in introspection ext) and a context.haruki block
// (visible in the consent session list).
func buildHydraConsentAcceptBody(input hydraConsentAcceptBodyInput) map[string]any {
	accessToken := map[string]any{"uid": input.UserID}
	if !input.GrantedAt.IsZero() {
		accessToken[harukiOAuth2.ConsentGrantedAtClaim] = input.GrantedAt.UnixMilli()
		accessToken[harukiOAuth2.ConsentRequestIDClaim] = input.ConsentRequestID
	}
	idToken := buildHydraOIDCIDTokenClaims(input.UserID, input.UserName, input.UserEmail, input.EmailVerified, input.GrantScope)
	if strings.EqualFold(strings.TrimSpace(input.SubjectType), "pairwise") {
		delete(idToken, "uid")
	}
	if input.SignIn != nil {
		idToken[signInClaim] = input.SignIn
	}
	body := map[string]any{
		"grant_scope":                 input.GrantScope,
		"grant_access_token_audience": input.GrantAudience,
		"remember":                    input.Remember,
		"remember_for":                input.RememberFor,
		"session": map[string]any{
			"access_token": accessToken,
			"id_token":     idToken,
		},
	}
	if device := input.Device; device != nil {
		accessToken["flow"] = "device"
		accessToken["device_flow_id"] = device.FlowID
		accessToken["device_label"] = device.Label
		body["context"] = map[string]any{
			"haruki": map[string]any{
				"flow":           "device",
				"device_flow_id": device.FlowID,
				"label":          device.Label,
				"label_source":   device.LabelSource,
				"approved_via":   hydraDeviceApprovedVia,
			},
		}
	}
	return body
}

// errHydraConsentClientDisabled refuses consent for a disabled or deleted
// client (updatedData.code "client_disabled").
var errHydraConsentClientDisabled = &oauth2CodedError{
	Status:  fiber.StatusForbidden,
	Code:    "client_disabled",
	Message: "oauth2 client is disabled",
}

// ensureHydraConsentClientActive refuses consent for a client an admin has
// disabled. Hydra ignores metadata.haruki.active, so without this check a
// disabled client still completes the authorization-code flow and receives
// fresh tokens. A deleted client reads as disabled, so the response does not
// tell the two apart, and a failed lookup refuses rather than lets it through,
// with the bearer middleware's 503 wording.
func ensureHydraConsentClientActive(ctx context.Context, hydraConfig *harukiOAuth2.HydraConfig, clientID string) error {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return errHydraConsentClientDisabled
	}
	active, err := checkHydraOAuth2ClientActive(hydraConfig)(ctx, clientID)
	if err != nil {
		harukiLogger.Errorf("OAuth2 consent client active check failed: client=%s err=%v", clientID, err)
		return fiber.NewError(fiber.StatusServiceUnavailable, "oauth2 client validation unavailable")
	}
	if !active {
		return errHydraConsentClientDisabled
	}
	return nil
}

func normalizeGrantedValues(allowed []string, requested []string) ([]string, error) {
	if len(requested) == 0 {
		return slices.Clone(allowed), nil
	}
	allowedSet := make(map[string]struct{}, len(allowed))
	for _, value := range allowed {
		allowedSet[value] = struct{}{}
	}
	values := make([]string, 0, len(requested))
	seen := make(map[string]struct{}, len(requested))
	for _, value := range requested {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := allowedSet[value]; !ok {
			return nil, fmt.Errorf("requested value %q is not allowed by hydra challenge", value)
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		values = append(values, value)
	}
	if len(values) == 0 && len(allowed) > 0 {
		return nil, fmt.Errorf("at least one grant value is required")
	}
	return values, nil
}

func ensureHydraConsentSubjectMatchesCurrentUser(c fiber.Ctx, consentReq *hydraConsentRequestResponse) error {
	if consentReq == nil {
		return fiber.NewError(fiber.StatusBadGateway, "invalid consent request")
	}
	return CurrentHydraSubjectMatches(c, consentReq.Subject)
}
