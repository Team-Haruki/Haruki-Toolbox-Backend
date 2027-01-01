package api

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"strings"

	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"

	json "encoding/json/v2"
)

func (s *SessionHandler) loginWithKratosPassword(ctx context.Context, identifier string, password string) (kratosAuthSubmitResponse, error) {
	flowID, err := s.initKratosSelfServiceFlow(ctx, "/self-service/login/api")
	if err != nil {
		return kratosAuthSubmitResponse{}, err
	}

	payload := map[string]any{
		"method":     "password",
		"identifier": strings.TrimSpace(identifier),
		"password":   password,
	}
	return s.submitKratosSelfServiceFlow(ctx, "/self-service/login", flowID, payload)
}

// activeKratosSession is the session that Kratos knows for these credentials.
func (s *SessionHandler) activeKratosSession(ctx context.Context, sessionToken string, cookieHeader string) (*kratosSessionWhoamiResponse, error) {
	if !s.hasKratosProviderConfigured() {
		return nil, fmt.Errorf("%w: kratos public url is not configured", errIdentityProviderUnavailable)
	}
	sessionToken = strings.TrimSpace(sessionToken)
	cookieHeader = strings.TrimSpace(cookieHeader)
	if sessionToken == "" && cookieHeader == "" {
		return nil, fmt.Errorf("%w: missing session token", errSessionUnauthorized)
	}

	whoami, err := s.fetchKratosWhoami(ctx, sessionToken, cookieHeader)
	if err != nil {
		return nil, err
	}
	if !whoami.Active {
		return nil, fmt.Errorf("%w: kratos session is not active", errSessionUnauthorized)
	}
	whoami.Identity.ID = strings.TrimSpace(whoami.Identity.ID)
	if whoami.Identity.ID == "" {
		return nil, fmt.Errorf("%w: kratos identity id is empty", errSessionUnauthorized)
	}
	return whoami, nil
}

func (s *SessionHandler) resolveKratosSession(ctx context.Context, sessionToken string, cookieHeader string) (*resolvedKratosSession, error) {
	whoami, err := s.activeKratosSession(ctx, sessionToken, cookieHeader)
	if err != nil {
		return nil, err
	}
	identityID := whoami.Identity.ID
	displayName := strings.TrimSpace(extractKratosIdentityName(whoami.Identity))
	var displayNamePtr *string
	if displayName != "" {
		displayNamePtr = &displayName
	}
	email := platformIdentity.NormalizeEmail(extractKratosIdentityEmail(whoami.Identity))
	emailVerified := extractKratosIdentityEmailVerification(whoami.Identity)
	userID, profile, err := s.resolveKratosIdentityWithProfile(ctx, identityID, email, emailVerified != nil && *emailVerified)
	if err != nil {
		return nil, err
	}
	s.syncResolvedUserProfile(ctx, userID, identityID, verifiedAddress(email, emailVerified), displayNamePtr, profile)
	return &resolvedKratosSession{
		SessionID:      strings.TrimSpace(whoami.ID),
		AssuranceLevel: whoami.AssuranceLevel,
		UserID:         userID,
		IdentityID:     identityID,
		Email:          email,
		DisplayName:    displayNamePtr,
		EmailVerified:  emailVerified,
	}, nil
}

func (s *SessionHandler) fetchKratosWhoami(ctx context.Context, sessionToken string, cookieHeader string) (*kratosSessionWhoamiResponse, error) {
	whoamiURL, err := buildProviderEndpoint(s.KratosPublicURL, "/sessions/whoami")
	if err != nil {
		return nil, fmt.Errorf("%w: %v", errIdentityProviderUnavailable, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, whoamiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: build request: %v", errIdentityProviderUnavailable, err)
	}
	req.Header.Set("Accept", "application/json")
	if sessionToken != "" {
		req.Header.Set(s.KratosSessionHeader, sessionToken)
	}
	if cookieHeader != "" {
		req.Header.Set("Cookie", cookieHeader)
	}

	resp, err := s.kratosHTTPClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: request whoami: %v", errIdentityProviderUnavailable, err)
	}
	defer func(body io.ReadCloser) {
		_ = body.Close()
	}(resp.Body)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%w: read whoami response: %v", errIdentityProviderUnavailable, err)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		var parsed kratosSessionWhoamiResponse
		if err := json.Unmarshal(body, &parsed); err != nil {
			return nil, fmt.Errorf("%w: decode whoami payload: %v", errIdentityProviderUnavailable, err)
		}
		return &parsed, nil
	case http.StatusUnauthorized:
		return nil, fmt.Errorf("%w: status %d", errSessionUnauthorized, resp.StatusCode)
	case http.StatusForbidden:
		return nil, fmt.Errorf("%w: %w", errSessionUnauthorized, errSessionLacksSecondFactor)
	case http.StatusNotFound:
		return nil, fmt.Errorf("%w: whoami endpoint returned 404", errIdentityProviderUnavailable)
	default:
		if resp.StatusCode >= http.StatusInternalServerError {
			return nil, fmt.Errorf("%w: status %d", errIdentityProviderUnavailable, resp.StatusCode)
		}
		return nil, fmt.Errorf("%w: status %d", errSessionUnauthorized, resp.StatusCode)
	}
}

func (s *SessionHandler) initKratosSelfServiceFlow(ctx context.Context, initPath string) (string, error) {
	if !s.hasKratosProviderConfigured() {
		return "", fmt.Errorf("%w: kratos public url is not configured", errIdentityProviderUnavailable)
	}
	targetURL, err := buildProviderEndpoint(s.KratosPublicURL, initPath)
	if err != nil {
		return "", fmt.Errorf("%w: %v", errIdentityProviderUnavailable, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return "", fmt.Errorf("%w: build request: %v", errIdentityProviderUnavailable, err)
	}
	req.Header.Set("Accept", "application/json")

	resp, err := s.kratosHTTPClient().Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: init flow request failed: %v", errIdentityProviderUnavailable, err)
	}
	defer func(body io.ReadCloser) {
		_ = body.Close()
	}(resp.Body)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("%w: read init flow response: %v", errIdentityProviderUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", classifyKratosFlowError(resp.StatusCode, body)
	}

	var parsed kratosFlowResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("%w: decode init flow response: %v", errIdentityProviderUnavailable, err)
	}
	flowID := strings.TrimSpace(parsed.ID)
	if flowID == "" {
		return "", fmt.Errorf("%w: empty flow id", errIdentityProviderUnavailable)
	}
	return flowID, nil
}

func (s *SessionHandler) submitKratosSelfServiceFlow(ctx context.Context, submitPath string, flowID string, payload map[string]any) (kratosAuthSubmitResponse, error) {
	if !s.hasKratosProviderConfigured() {
		return kratosAuthSubmitResponse{}, fmt.Errorf("%w: kratos public url is not configured", errIdentityProviderUnavailable)
	}
	targetURL, err := buildProviderEndpoint(s.KratosPublicURL, submitPath)
	if err != nil {
		return kratosAuthSubmitResponse{}, fmt.Errorf("%w: %v", errIdentityProviderUnavailable, err)
	}

	endpoint, err := url.Parse(targetURL)
	if err != nil {
		return kratosAuthSubmitResponse{}, fmt.Errorf("%w: invalid submit url: %v", errIdentityProviderUnavailable, err)
	}
	query := endpoint.Query()
	query.Set("flow", strings.TrimSpace(flowID))
	endpoint.RawQuery = query.Encode()

	encoded, err := json.Marshal(payload)
	if err != nil {
		return kratosAuthSubmitResponse{}, fmt.Errorf("%w: encode payload: %v", errIdentityProviderUnavailable, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint.String(), bytes.NewReader(encoded))
	if err != nil {
		return kratosAuthSubmitResponse{}, fmt.Errorf("%w: build submit request: %v", errIdentityProviderUnavailable, err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")

	resp, err := s.kratosHTTPClient().Do(req)
	if err != nil {
		return kratosAuthSubmitResponse{}, fmt.Errorf("%w: submit flow request failed: %v", errIdentityProviderUnavailable, err)
	}
	defer func(body io.ReadCloser) {
		_ = body.Close()
	}(resp.Body)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return kratosAuthSubmitResponse{}, fmt.Errorf("%w: read submit response: %v", errIdentityProviderUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		return kratosAuthSubmitResponse{}, classifyKratosFlowError(resp.StatusCode, body)
	}

	var parsed kratosAuthSubmitResponse
	if err := json.Unmarshal(body, &parsed); err != nil {
		return kratosAuthSubmitResponse{}, fmt.Errorf("%w: decode submit response: %v", errIdentityProviderUnavailable, err)
	}
	parsed.SessionToken = strings.TrimSpace(parsed.SessionToken)
	if parsed.SessionToken == "" {
		return kratosAuthSubmitResponse{}, fmt.Errorf("%w: empty session token in response", errIdentityProviderUnavailable)
	}
	return parsed, nil
}

func classifyKratosFlowError(statusCode int, body []byte) error {
	bodyText := strings.TrimSpace(string(body))
	var payload kratosErrorPayload
	_ = json.Unmarshal(body, &payload)
	reason := strings.TrimSpace(extractKratosErrorReason(payload, bodyText))
	reasonLower := strings.ToLower(reason)

	switch statusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		return fmt.Errorf("%w: %s", errKratosInvalidCredentials, reason)
	case http.StatusConflict:
		return fmt.Errorf("%w: %s", errKratosIdentityConflict, reason)
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		if strings.Contains(reasonLower, "already exists") ||
			strings.Contains(reasonLower, "exists already") ||
			strings.Contains(reasonLower, "already been registered") {
			return fmt.Errorf("%w: %s", errKratosIdentityConflict, reason)
		}
		if strings.Contains(reasonLower, "identifier") || strings.Contains(reasonLower, "password") || strings.Contains(reasonLower, "trait") {
			return fmt.Errorf("%w: %s", errKratosInvalidInput, reason)
		}
		return fmt.Errorf("%w: %s", errKratosInvalidCredentials, reason)
	default:
		if statusCode >= http.StatusInternalServerError {
			return fmt.Errorf("%w: status=%d reason=%s", errIdentityProviderUnavailable, statusCode, reason)
		}
		return fmt.Errorf("%w: status=%d reason=%s", errKratosInvalidInput, statusCode, reason)
	}
}

func extractKratosErrorReason(payload kratosErrorPayload, fallback string) string {
	if payload.Error != nil {
		if text := strings.TrimSpace(payload.Error.Reason); text != "" {
			return text
		}
		if text := strings.TrimSpace(payload.Error.Text); text != "" {
			return text
		}
	}
	if payload.UI != nil {
		for _, item := range payload.UI.Messages {
			if text := strings.TrimSpace(item.Text); text != "" {
				return text
			}
		}
	}
	if fallback != "" {
		return fallback
	}
	return "kratos flow request failed"
}

func buildProviderEndpoint(baseURL, endpointPath string) (string, error) {
	baseURL = strings.TrimSpace(baseURL)
	if baseURL == "" {
		return "", fmt.Errorf("provider base URL is not configured")
	}
	parsedBase, err := url.Parse(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid provider base URL: %w", err)
	}
	if parsedBase.Scheme == "" || parsedBase.Host == "" {
		return "", fmt.Errorf("invalid provider base URL")
	}

	cleanPath := endpointPath
	if cleanPath == "" {
		cleanPath = "/"
	}
	if !strings.HasPrefix(cleanPath, "/") {
		cleanPath = "/" + cleanPath
	}

	basePath := strings.TrimRight(parsedBase.EscapedPath(), "/")
	if basePath == "" {
		parsedBase.Path = cleanPath
		return parsedBase.String(), nil
	}

	joined := path.Clean(strings.TrimRight(basePath, "/") + cleanPath)
	if !strings.HasPrefix(joined, "/") {
		joined = "/" + joined
	}
	parsedBase.Path = joined
	return parsedBase.String(), nil
}
