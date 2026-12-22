package api

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func newKratosSessionTestHandler(t *testing.T, answer http.HandlerFunc) *SessionHandler {
	t.Helper()
	server := httptest.NewServer(answer)
	t.Cleanup(server.Close)
	handler := NewSessionHandler(nil, "")
	handler.ConfigureIdentityProvider("kratos", server.URL, server.URL, "", "", true, true, 2*time.Second, nil)
	return handler
}

func TestActiveKratosSessionReturnsItsTimes(t *testing.T) {
	session := `{"id":"session-1","active":true,"expires_at":"2099-01-02T03:04:05Z","authenticated_at":"2026-12-22T12:00:01.5Z",` +
		`"issued_at":"2026-12-22T12:00:00.123456Z","authenticator_assurance_level":"aal2","identity":{"id":"identity-1"}}`
	handler := newKratosSessionTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/sessions/session-1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(session))
	})
	got, err := handler.ActiveKratosSession(t.Context(), "identity-1", "session-1")
	if err != nil {
		t.Fatal(err)
	}
	want := KratosSession{
		ID: "session-1", IdentityID: "identity-1", AssuranceLevel: "aal2",
		IssuedAt:        time.Date(2026, 12, 22, 12, 0, 0, 123456000, time.UTC),
		AuthenticatedAt: time.Date(2026, 12, 22, 12, 0, 1, 500000000, time.UTC),
		ExpiresAt:       time.Date(2099, 1, 2, 3, 4, 5, 0, time.UTC),
	}
	if got != want {
		t.Errorf("session = %+v, want %+v", got, want)
	}
	if _, err := handler.ActiveKratosSession(t.Context(), "identity-2", "session-1"); err == nil {
		t.Error("the session of another identity was returned")
	}
	session = `{"id":"session-1","active":true,"expires_at":"2099-01-02T03:04:05Z","authenticated_at":"2026-12-22T12:00:01Z","identity":{"id":"identity-1"}}`
	if _, err := handler.ActiveKratosSession(t.Context(), "identity-1", "session-1"); !IsIdentityProviderUnavailableError(err) {
		t.Errorf("a session without its start: %v", err)
	}
}

func TestBrowserKratosSession(t *testing.T) {
	handler := newKratosSessionTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if len(r.Cookies()) != 1 || r.Cookies()[0].Name != defaultKratosSessionCookie {
			t.Errorf("cookies = %v, want the session cookie alone", r.Cookies())
		}
		switch r.Cookies()[0].Value {
		case "active":
			_, _ = w.Write([]byte(`{"id":"session-1","active":true,"identity":{"id":"identity-1"}}`))
		case "inactive":
			_, _ = w.Write([]byte(`{"id":"session-1","active":false,"identity":{"id":"identity-1"}}`))
		case "one-factor-missing":
			w.WriteHeader(http.StatusForbidden)
		case "over":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	})
	for cookie, want := range map[string][2]string{"active": {"identity-1", "session-1"}, "inactive": {}, "one-factor-missing": {}, "over": {}, "": {}} {
		identityID, sessionID, err := handler.BrowserKratosSession(t.Context(), cookie)
		if err != nil || [2]string{identityID, sessionID} != want {
			t.Errorf("%q: %q %q %v, want %q", cookie, identityID, sessionID, err, want)
		}
	}
	if _, _, err := handler.BrowserKratosSession(t.Context(), "kratos-is-down"); !IsIdentityProviderUnavailableError(err) {
		t.Errorf("Kratos is down: %v", err)
	}
}
