package oauth2

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"

	json "encoding/json/v2"
	"github.com/gofiber/fiber/v3"
)

func getHydraLoginRequest(ctx context.Context, hydraConfig *harukiOAuth2.HydraConfig, challenge string) (*hydraLoginRequestResponse, error) {
	response, err := sendHydraAdminRequest(ctx, hydraConfig, http.MethodGet, "/admin/oauth2/auth/requests/login", url.Values{"login_challenge": {challenge}}, nil)
	if err != nil {
		return nil, err
	}
	var parsed hydraLoginRequestResponse
	if err := json.Unmarshal(response, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode hydra login request: %w", err)
	}
	return &parsed, nil
}

func getHydraConsentRequest(ctx context.Context, hydraConfig *harukiOAuth2.HydraConfig, challenge string) (*hydraConsentRequestResponse, error) {
	response, err := sendHydraAdminRequest(ctx, hydraConfig, http.MethodGet, "/admin/oauth2/auth/requests/consent", url.Values{"consent_challenge": {challenge}}, nil)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		hydraConsentRequestResponse
		Context struct {
			SignIn *signInFacts `json:"seiunx_auth"`
		} `json:"context"`
	}
	if err := json.Unmarshal(response, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode hydra consent request: %w", err)
	}
	parsed.signIn = parsed.Context.SignIn
	return &parsed.hydraConsentRequestResponse, nil
}

func getHydraLogoutRequest(ctx context.Context, hydraConfig *harukiOAuth2.HydraConfig, challenge string) (*hydraLogoutRequestResponse, error) {
	response, err := sendHydraAdminRequest(ctx, hydraConfig, http.MethodGet, "/admin/oauth2/auth/requests/logout", url.Values{"logout_challenge": {challenge}}, nil)
	if err != nil {
		return nil, err
	}
	var parsed hydraLogoutRequestResponse
	if err := json.Unmarshal(response, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode hydra logout request: %w", err)
	}
	return &parsed, nil
}

func sendHydraAdminJSON(ctx context.Context, hydraConfig *harukiOAuth2.HydraConfig, method string, endpointPath string, query url.Values, payload map[string]any) (*hydraRedirectResponse, error) {
	response, err := sendHydraAdminRequest(ctx, hydraConfig, method, endpointPath, query, payload)
	if err != nil {
		return nil, err
	}
	var parsed hydraRedirectResponse
	if err := json.Unmarshal(response, &parsed); err != nil {
		return nil, fmt.Errorf("failed to decode hydra redirect response: %w", err)
	}
	return &parsed, nil
}

// maxChallengeBytes bounds a challenge or verifier that is passed on to Hydra in
// a query. Login, consent and device challenges of Hydra v26 are the encrypted
// flow, about 2.5 KiB plus 4/3 of whatever the client put into the authorization
// URL, and they reached us in a URL, which proxies cut at 8 KiB.
const maxChallengeBytes = 8 << 10

func sendHydraAdminRequest(ctx context.Context, hydraConfig *harukiOAuth2.HydraConfig, method string, endpointPath string, query url.Values, payload map[string]any) ([]byte, error) {
	for name := range query {
		if strings.HasSuffix(name, "_challenge") && len(query.Get(name)) > maxChallengeBytes {
			return nil, fiber.NewError(fiber.StatusBadRequest, "challenge is too long")
		}
	}
	targetURL, err := hydraConfig.AdminEndpoint(endpointPath)
	if err != nil {
		return nil, err
	}
	if encoded := query.Encode(); encoded != "" {
		targetURL += "?" + encoded
	}

	var requestBody []byte
	if payload != nil {
		requestBody, err = json.Marshal(payload)
		if err != nil {
			return nil, fmt.Errorf("failed to encode hydra request body: %w", err)
		}
	}

	req, err := http.NewRequestWithContext(ctx, method, targetURL, bytes.NewReader(requestBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create hydra request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if clientID, clientSecret := hydraConfig.ClientCredentials(); clientID != "" {
		req.SetBasicAuth(clientID, clientSecret)
	}

	resp, err := hydraConfig.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to call hydra: %w", err)
	}
	defer func(body io.ReadCloser) {
		_ = body.Close()
	}(resp.Body)

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read hydra response: %w", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		message := http.StatusText(resp.StatusCode)
		var hydraErr hydraErrorResponse
		if err := json.Unmarshal(body, &hydraErr); err == nil {
			for _, candidate := range []string{hydraErr.ErrorDescription, hydraErr.Message, hydraErr.Error} {
				if strings.TrimSpace(candidate) != "" {
					message = candidate
					break
				}
			}
		}
		return nil, &hydraRequestError{Status: resp.StatusCode, Message: message}
	}

	return body, nil
}
