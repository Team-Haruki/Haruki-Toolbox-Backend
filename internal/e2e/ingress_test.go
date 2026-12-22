//go:build identity_e2e

package e2e

import (
	"bytes"
	json "encoding/json/v2"
	"io"
	"net/http"
	"strings"
	"testing"
)

// TestOriginCheck submits the right password from a page that is not the frontend's, and from a
// program that names no page.
func TestOriginCheck(t *testing.T) {
	_, user := newUser(t, "Origin user")
	for name, origin := range map[string]string{"another page": "https://elsewhere.e2e.test", "no page": ""} {
		b := newBrowser(t)
		form := b.form("login/browser")
		values := map[string]any{"method": "password", "identifier": user.email, "password": user.password}
		for _, node := range form.UI.Nodes {
			if node.Attributes.Name == "csrf_token" {
				values["csrf_token"] = node.Attributes.Value
			}
		}
		body, err := json.Marshal(values)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, form.UI.Action, bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		resp, err := b.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		answer, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}

		wantStatus, wantSession := http.StatusOK, http.StatusOK
		if stack.enforceOrigin {
			wantStatus, wantSession = http.StatusForbidden, http.StatusUnauthorized
			if !strings.Contains(string(answer), "untrusted request origin") {
				t.Errorf("%s: the refusal is not that of the ingress: %s", name, answer)
			}
		}
		if resp.StatusCode != wantStatus {
			t.Errorf("%s: sign-in: %d, want %d: %s", name, resp.StatusCode, wantStatus, answer)
		}
		if status, _ := b.whoAmI(nil); status != wantSession {
			t.Errorf("%s: after the sign-in: %d, want %d", name, status, wantSession)
		}
	}
}

// TestInternalRoutes looks for what the backend serves to the identity services alone: it must
// be there on the relay, and on no port that something else reaches.
func TestInternalRoutes(t *testing.T) {
	const route = "/internal/identity/health"
	public := &http.Client{Transport: stack}
	for _, test := range []struct {
		name, address string
		client        *http.Client
		status        int
	}{
		{"the relay", stack.relay + route, direct, http.StatusNoContent},
		{"the API's host", stack.api + route, public, http.StatusNotFound},
		{"the sign-in host", stack.auth + route, public, http.StatusNotFound},
		{"the backend's published port", stack.backend + route, direct, http.StatusNotFound},
		{"the relay, for the API", stack.relay + "/api/health", direct, http.StatusNotFound},
		{"the relay, for other internal routes", stack.relay + "/internal/oauth2/introspect", direct, http.StatusNotFound},
	} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, test.address, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := test.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != test.status {
			t.Errorf("%s: %d, want %d", test.name, resp.StatusCode, test.status)
		}
	}
}
