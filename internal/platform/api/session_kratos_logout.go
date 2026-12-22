package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"

	json "encoding/json/v2"
)

// EndBrowserKratosSession ends the session of a Kratos session cookie and tells
// whether there was one. It uses the logout flow of Kratos: unlike whoami, that
// also takes a session in which the user's second factor is still missing.
func (s *SessionHandler) EndBrowserKratosSession(ctx context.Context, sessionCookie string) (bool, error) {
	if sessionCookie == "" {
		return false, nil
	}
	var flow struct {
		LogoutToken string `json:"logout_token"`
	}
	status, err := s.callKratosLogout(ctx, "/self-service/logout/browser", nil, sessionCookie, &flow)
	switch {
	case err != nil:
		return false, err
	case status == http.StatusUnauthorized:
		return false, nil
	case status != http.StatusOK || flow.LogoutToken == "":
		return false, fmt.Errorf("%w: starting the logout failed status=%d", errIdentityProviderUnavailable, status)
	}
	status, err = s.callKratosLogout(ctx, "/self-service/logout", url.Values{"token": {flow.LogoutToken}}, sessionCookie, nil)
	switch {
	case err != nil:
		return false, err
	case status == http.StatusNoContent, status == http.StatusUnauthorized: // the latter: it has ended meanwhile
		return true, nil
	}
	return false, fmt.Errorf("%w: logout failed status=%d", errIdentityProviderUnavailable, status)
}

// callKratosLogout sends one request of the logout flow and decodes a 200 into
// answer.
func (s *SessionHandler) callKratosLogout(ctx context.Context, path string, query url.Values, sessionCookie string, answer any) (status int, err error) {
	endpoint, err := buildProviderEndpoint(s.KratosPublicURL, path)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", errIdentityProviderUnavailable, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, fmt.Errorf("%w: build logout request: %v", errIdentityProviderUnavailable, err)
	}
	req.URL.RawQuery = query.Encode()
	req.Header.Set("Accept", "application/json")
	req.AddCookie(&http.Cookie{Name: s.KratosSessionCookie, Value: sessionCookie})
	resp, err := s.kratosHTTPClient().Do(req)
	if err != nil {
		// The client's error is left out: it holds the address with the token.
		return 0, fmt.Errorf("%w: logout request failed", errIdentityProviderUnavailable)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK && answer != nil {
		if err := json.UnmarshalRead(io.LimitReader(resp.Body, 64<<10), answer); err != nil {
			return 0, fmt.Errorf("%w: decode logout response: %v", errIdentityProviderUnavailable, err)
		}
	}
	return resp.StatusCode, nil
}
