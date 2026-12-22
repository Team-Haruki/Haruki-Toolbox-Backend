package api

import (
	"context"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestKratosIdentityHasPassword(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/admin/identities/with-password":
			_, _ = w.Write([]byte(`{"id":"with-password","traits":{"email":"a@example.com"},"credentials":{"password":{"type":"password","identifiers":["a@example.com"]},"oidc":{"type":"oidc"}}}`))
		case "/admin/identities/social-only":
			_, _ = w.Write([]byte(`{"id":"social-only","traits":{"email":"b@example.com"},"credentials":{"oidc":{"type":"oidc","identifiers":["github:1"]}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404}}`))
		}
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	for id, want := range map[string]bool{"with-password": true, "social-only": false} {
		got, err := handler.KratosIdentityHasPassword(context.Background(), id)
		if err != nil || got != want {
			t.Fatalf("KratosIdentityHasPassword(%s) = %v, %v; want %v", id, got, err, want)
		}
	}
	if got, err := handler.KratosIdentityHasPassword(context.Background(), "missing"); err == nil || got {
		t.Fatalf("missing identity = %v, %v; want an error", got, err)
	}
	if got, err := handler.KratosIdentityHasPassword(context.Background(), " "); err == nil || got {
		t.Fatalf("empty identity = %v, %v; want an error", got, err)
	}
}

func TestKratosIdentityHasSecondFactor(t *testing.T) {
	credentials := map[string]string{
		"none":          `{"password":{},"passkey":{},"oidc":{},"code":{}}`,
		"totp":          `{"password":{},"totp":{}}`,
		"webauthn":      `{"password":{},"webauthn":{}}`,
		"lookup_secret": `{"password":{},"lookup_secret":{}}`,
	}
	handler := newKratosSessionTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimPrefix(r.URL.Path, "/admin/identities/")
		if credentials[id] == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"id":"` + id + `","credentials":` + credentials[id] + `}`))
	})
	for id := range credentials {
		if got, err := handler.KratosIdentityHasSecondFactor(t.Context(), id); err != nil || got != (id != "none") {
			t.Errorf("%s: %v, %v", id, got, err)
		}
	}
	if got, err := handler.KratosIdentityHasSecondFactor(t.Context(), "missing"); err == nil || got {
		t.Errorf("missing identity: %v, %v; want an error", got, err)
	}
}

func TestKratosCredentialChanges(t *testing.T) {
	handler := newKratosSessionTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/admin/identities/identity-1" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"id":"identity-1","credentials":{"password":{"type":"password","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-12-22T12:00:00.5Z"},"totp":{"type":"totp"}}}`))
	})
	want := map[string]time.Time{"password": time.Date(2026, 12, 22, 12, 0, 0, 500000000, time.UTC)}
	if got, err := handler.KratosCredentialChanges(t.Context(), "identity-1"); err != nil || !maps.Equal(got, want) {
		t.Errorf("changes = %v, %v, want %v", got, err, want)
	}
	if _, err := handler.KratosCredentialChanges(t.Context(), "missing"); err == nil {
		t.Error("no error for a missing identity")
	}
}
