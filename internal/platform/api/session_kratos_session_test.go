package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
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

func TestKratosSessionOver(t *testing.T) {
	const active = `{"id":"%s","active":%t,"expires_at":"%s","identity":{"id":"identity-1"}}`
	handler := newKratosSessionTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		switch id := strings.TrimPrefix(r.URL.Path, "/admin/sessions/"); id {
		case "active":
			_, _ = fmt.Fprintf(w, active, id, true, "2099-01-02T03:04:05Z")
		case "signed-out":
			_, _ = fmt.Fprintf(w, active, id, false, "2099-01-02T03:04:05Z")
		case "expired":
			_, _ = fmt.Fprintf(w, active, id, true, "2020-01-02T03:04:05Z")
		case "deleted":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusBadGateway)
		}
	})
	for session, want := range map[string]bool{"active": false, "signed-out": true, "expired": true, "deleted": true} {
		if over, err := handler.KratosSessionOver(t.Context(), "identity-1", session); err != nil || over != want {
			t.Errorf("%s: over %t, %v", session, over, err)
		}
	}
	if over, err := handler.KratosSessionOver(t.Context(), "identity-1", "kratos-is-down"); over || !IsIdentityProviderUnavailableError(err) {
		t.Errorf("Kratos is down: over %t, %v", over, err)
	}
	if _, err := handler.ActiveKratosSession(t.Context(), "identity-1", "deleted"); !IsIdentityProviderUnavailableError(err) {
		t.Errorf("a deleted session where one is needed: %v", err)
	}
}

func TestEndBrowserKratosSession(t *testing.T) {
	var ended []string
	handler := newKratosSessionTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Accept") != "application/json" || len(r.Cookies()) != 1 || r.Cookies()[0].Name != defaultKratosSessionCookie {
			t.Errorf("request = %s %s %v, want a JSON GET with the session cookie alone", r.Method, r.Header.Get("Accept"), r.Cookies())
		}
		session := r.Cookies()[0].Value
		switch {
		case session == "over":
			w.WriteHeader(http.StatusUnauthorized)
		case session == "kratos-is-down":
			w.WriteHeader(http.StatusBadGateway)
		case r.URL.Path == "/self-service/logout/browser" && session == "no-token":
			_, _ = w.Write([]byte(`{}`))
		case r.URL.Path == "/self-service/logout/browser":
			_, _ = fmt.Fprintf(w, `{"logout_url":"https://auth.example.com/","logout_token":"a+token&of=%s"}`, session)
		case r.URL.Path != "/self-service/logout" || r.URL.Query().Get("token") != "a+token&of="+session:
			t.Errorf("unexpected request %s", r.URL)
		case session == "ends-meanwhile":
			w.WriteHeader(http.StatusUnauthorized)
		case session == "goes-down-meanwhile":
			w.WriteHeader(http.StatusBadGateway)
		default:
			ended = append(ended, session)
			w.WriteHeader(http.StatusNoContent)
		}
	})
	for session, want := range map[string]bool{"active": true, "ends-meanwhile": true, "over": false, "": false} {
		if found, err := handler.EndBrowserKratosSession(t.Context(), session); err != nil || found != want {
			t.Errorf("%q: %t, %v, want %t", session, found, err, want)
		}
	}
	for _, session := range []string{"kratos-is-down", "goes-down-meanwhile", "no-token"} {
		if found, err := handler.EndBrowserKratosSession(t.Context(), session); found || !IsIdentityProviderUnavailableError(err) {
			t.Errorf("%q: %t, %v, want an error", session, found, err)
		}
	}
	if !slices.Equal(ended, []string{"active"}) {
		t.Errorf("ended = %v", ended)
	}
}

// With linked logout, revoking the sessions of a user is done when the
// applications' logins have ended too, whether or not Kratos still had a session.
func TestSessionsRevokedDecidesOnTheRevocation(t *testing.T) {
	status := map[string]int{"signed-in": http.StatusNoContent, "signed-out": http.StatusNotFound, "kratos-is-down": http.StatusBadGateway}
	handler := newKratosSessionTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		identity, _ := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/admin/identities/"), "/sessions")
		w.WriteHeader(status[identity])
	})
	if err := handler.RevokeKratosSessionsByIdentityID(t.Context(), "signed-out"); !IsKratosIdentityUnmappedError(err) {
		t.Errorf("without linked logout: %v", err)
	}
	var told []string
	var failure error
	handler.SessionsRevoked = func(_ context.Context, identityID string) error {
		told = append(told, identityID)
		return failure
	}
	for _, failure = range []error{nil, errors.New("Hydra is down")} {
		told = nil
		for _, identity := range []string{"signed-in", "signed-out"} {
			if err := handler.RevokeKratosSessionsByIdentityID(t.Context(), " "+identity); !errors.Is(err, failure) {
				t.Errorf("%s: %v, want %v", identity, err, failure)
			}
		}
		if err := handler.RevokeKratosSessionsByIdentityID(t.Context(), "kratos-is-down"); !IsIdentityProviderUnavailableError(err) {
			t.Errorf("Kratos is down: %v", err)
		}
		if want := []string{"signed-in", "signed-out"}; !slices.Equal(told, want) {
			t.Errorf("told of %v, want %v", told, want)
		}
	}
}
