package api

import (
	"context"
	json "encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestVerifyKratosPasswordInvalidCredentials(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/self-service/login/api":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"flow-login-2"}`))
			return
		case r.Method == http.MethodPost && r.URL.Path == "/self-service/login":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":{"reason":"The password is invalid"}}`))
			return
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", server.URL, "", "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	err := handler.VerifyKratosPassword(context.Background(), "u@example.com", "wrong")
	if err == nil {
		t.Fatalf("expected invalid credentials error, got nil")
	}
	if !IsKratosInvalidCredentialsError(err) {
		t.Fatalf("expected invalid credentials error, got %v", err)
	}
}

func TestVerifyKratosPasswordRevokesTemporarySession(t *testing.T) {
	t.Parallel()

	var revokedSessionID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/self-service/login/api":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"verify-flow-1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/self-service/login":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"session_token":"verify-session-token-1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/sessions/whoami":
			if got := r.Header.Get("X-Session-Token"); got != "verify-session-token-1" {
				t.Fatalf("X-Session-Token = %q, want %q", got, "verify-session-token-1")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"kratos-session-id-1","active":true,"identity":{"id":"identity-verify-1","traits":{"email":"verify@example.com"}}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/admin/sessions/kratos-session-id-1":
			revokedSessionID = "kratos-session-id-1"
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", server.URL, server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	if err := handler.VerifyKratosPassword(context.Background(), "verify@example.com", "secret"); err != nil {
		t.Fatalf("VerifyKratosPassword returned error: %v", err)
	}
	if revokedSessionID != "kratos-session-id-1" {
		t.Fatalf("revokedSessionID = %q, want %q", revokedSessionID, "kratos-session-id-1")
	}
}

func TestVerifyKratosPasswordReturnsErrorWhenRevokeFails(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/self-service/login/api":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"verify-flow-2"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/self-service/login":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"session_token":"verify-session-token-2"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/sessions/whoami":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"kratos-session-id-2","active":true,"identity":{"id":"identity-verify-2","traits":{"email":"verify2@example.com"}}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/admin/sessions/kratos-session-id-2":
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"temporary unavailable"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", server.URL, server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	err := handler.VerifyKratosPassword(context.Background(), "verify2@example.com", "secret")
	if err == nil {
		t.Fatalf("expected revoke failure error, got nil")
	}
	if !IsIdentityProviderUnavailableError(err) {
		t.Fatalf("expected identity provider unavailable error, got %v", err)
	}
}

func TestVerifyKratosPasswordByIdentityIDSuccess(t *testing.T) {
	t.Parallel()

	var revokedSessionID string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/admin/identities/identity-verify-id-1":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"identity-verify-id-1","traits":{"email":" verify-id@example.com "}}`))
		case r.Method == http.MethodGet && r.URL.Path == "/self-service/login/api":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"verify-by-id-flow-1"}`))
		case r.Method == http.MethodPost && r.URL.Path == "/self-service/login":
			if flow := r.URL.Query().Get("flow"); flow != "verify-by-id-flow-1" {
				t.Fatalf("flow query = %q, want %q", flow, "verify-by-id-flow-1")
			}
			var payload map[string]any
			if err := json.UnmarshalRead(r.Body, &payload); err != nil {
				t.Fatalf("Decode payload failed: %v", err)
			}
			if payload["method"] != "password" {
				t.Fatalf("method = %v, want %q", payload["method"], "password")
			}
			if payload["identifier"] != "verify-id@example.com" {
				t.Fatalf("identifier = %v, want %q", payload["identifier"], "verify-id@example.com")
			}
			if payload["password"] != "secret" {
				t.Fatalf("password = %v, want %q", payload["password"], "secret")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"session_token":"verify-by-id-token-1"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/sessions/whoami":
			if got := r.Header.Get("X-Session-Token"); got != "verify-by-id-token-1" {
				t.Fatalf("X-Session-Token = %q, want %q", got, "verify-by-id-token-1")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"kratos-session-id-by-id-1","active":true,"identity":{"id":"identity-verify-id-1","traits":{"email":"verify-id@example.com"}}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/admin/sessions/kratos-session-id-by-id-1":
			revokedSessionID = "kratos-session-id-by-id-1"
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", server.URL, server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	if err := handler.VerifyKratosPasswordByIdentityID(context.Background(), "identity-verify-id-1", "secret"); err != nil {
		t.Fatalf("VerifyKratosPasswordByIdentityID returned error: %v", err)
	}
	if revokedSessionID != "kratos-session-id-by-id-1" {
		t.Fatalf("revokedSessionID = %q, want %q", revokedSessionID, "kratos-session-id-by-id-1")
	}
}

func TestVerifyKratosPasswordByIdentityIDIdentityNotFound(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/admin/identities/missing-identity" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", server.URL, server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	err := handler.VerifyKratosPasswordByIdentityID(context.Background(), "missing-identity", "secret")
	if err == nil {
		t.Fatalf("expected error, got nil")
	}
	if !IsKratosIdentityUnmappedError(err) {
		t.Fatalf("expected kratos identity unmapped error, got %v", err)
	}
}

func TestUsesKratosProvider(t *testing.T) {
	t.Parallel()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "")
	if handler.UsesKratosProvider() {
		t.Fatalf("UsesKratosProvider should be false by default")
	}

	handler.ConfigureIdentityProvider("kratos", "http://kratos.example", "", "", "", true, true, 2*time.Second, nil)
	if !handler.UsesKratosProvider() {
		t.Fatalf("UsesKratosProvider should be true when provider=kratos and kratos URL set")
	}

	for _, provider := range []string{"", "local", "auto", "hybrid", " KRATOS ", "unknown"} {
		handler.ConfigureIdentityProvider(provider, "http://kratos.example", "", "", "", true, true, 2*time.Second, nil)
		if handler.SessionProvider != sessionProviderKratos {
			t.Fatalf("SessionProvider for %q = %q, want %q", provider, handler.SessionProvider, sessionProviderKratos)
		}
		if !handler.UsesKratosProvider() {
			t.Fatalf("legacy provider %q should be coerced to kratos mode", provider)
		}
	}

	// A value set directly on the struct is still Kratos mode.
	handler.SessionProvider = "local"
	if !handler.UsesKratosProvider() {
		t.Fatalf("UsesKratosProvider should not depend on the SessionProvider value")
	}

	handler.ConfigureIdentityProvider("kratos", "", "", "", "", true, true, 2*time.Second, nil)
	if handler.UsesKratosProvider() {
		t.Fatalf("UsesKratosProvider should be false without a Kratos URL")
	}
}

func TestClassifyKratosFlowErrorDetectsConflict(t *testing.T) {
	body := []byte(`{"error":{"reason":"A user with this email address exists already."}}`)
	if err := classifyKratosFlowError(http.StatusBadRequest, body); !IsKratosIdentityConflictError(err) {
		t.Fatalf("expected conflict error, got %v", err)
	}
}

func TestExtractKratosErrorReasonFallsBackToBody(t *testing.T) {
	t.Parallel()

	reason := extractKratosErrorReason(kratosErrorPayload{}, "raw-body-error")
	if reason != "raw-body-error" {
		t.Fatalf("reason = %q, want %q", reason, "raw-body-error")
	}

	reason = extractKratosErrorReason(kratosErrorPayload{}, "")
	if !strings.Contains(reason, "failed") {
		t.Fatalf("reason = %q, expected fallback message", reason)
	}
}

func TestUpdateKratosPasswordByIdentityIDPatchSuccess(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path != "/admin/identities/identity-1" {
			t.Fatalf("path = %q, want %q", r.URL.Path, "/admin/identities/identity-1")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	if err := handler.UpdateKratosPasswordByIdentityID(context.Background(), "identity-1", "new-pass"); err != nil {
		t.Fatalf("UpdateKratosPasswordByIdentityID returned error: %v", err)
	}
}

func TestUpdateKratosPasswordByIdentityIDFallbackToPut(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPatch:
			w.WriteHeader(http.StatusMethodNotAllowed)
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"identity-2","schema_id":"default","state":"active","traits":{"email":"u@example.com"}}`))
		case http.MethodPut:
			var payload map[string]any
			if err := json.UnmarshalRead(r.Body, &payload); err != nil {
				t.Fatalf("Decode payload failed: %v", err)
			}
			credentials, ok := payload["credentials"].(map[string]any)
			if !ok {
				t.Fatalf("credentials missing in update payload")
			}
			password, ok := credentials["password"].(map[string]any)
			if !ok {
				t.Fatalf("password credentials missing in update payload")
			}
			configValue, ok := password["config"].(map[string]any)
			if !ok {
				t.Fatalf("password config missing in update payload")
			}
			if configValue["password"] != "new-pass-2" {
				t.Fatalf("password value = %v, want %q", configValue["password"], "new-pass-2")
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	if err := handler.UpdateKratosPasswordByIdentityID(context.Background(), "identity-2", "new-pass-2"); err != nil {
		t.Fatalf("UpdateKratosPasswordByIdentityID returned error: %v", err)
	}
}

func TestRevokeKratosSessionsByIdentityID(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path != "/admin/identities/identity-revoke-1/sessions" {
			t.Fatalf("path = %q, want %q", r.URL.Path, "/admin/identities/identity-revoke-1/sessions")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	if err := handler.RevokeKratosSessionsByIdentityID(context.Background(), "identity-revoke-1"); err != nil {
		t.Fatalf("RevokeKratosSessionsByIdentityID returned error: %v", err)
	}
}

func TestRevokeKratosSessionsByIdentityIDNotFound(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"reason":"identity not found"}}`))
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	err := handler.RevokeKratosSessionsByIdentityID(context.Background(), "identity-revoke-not-found")
	if err == nil {
		t.Fatalf("expected not found error, got nil")
	}
	if !IsKratosIdentityUnmappedError(err) {
		t.Fatalf("expected unmapped error, got %v", err)
	}
}

func TestListKratosSessionsByIdentityID(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path != "/admin/identities/identity-list-1/sessions" {
			t.Fatalf("path = %q, want %q", r.URL.Path, "/admin/identities/identity-list-1/sessions")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"session-a","active":true,"expires_at":"2030-01-02T03:04:05Z"},{"id":"session-b","active":false}]`))
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	sessions, err := handler.ListKratosSessionsByIdentityID(context.Background(), "identity-list-1")
	if err != nil {
		t.Fatalf("ListKratosSessionsByIdentityID returned error: %v", err)
	}
	if len(sessions) != 2 {
		t.Fatalf("len(sessions) = %d, want 2", len(sessions))
	}
	if sessions[0].ID != "session-a" || !sessions[0].Active || sessions[0].ExpiresAt == nil {
		t.Fatalf("unexpected first session: %#v", sessions[0])
	}
	if sessions[1].ID != "session-b" || sessions[1].Active || sessions[1].ExpiresAt != nil {
		t.Fatalf("unexpected second session: %#v", sessions[1])
	}
}

func TestResolveKratosSessionID(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/sessions/whoami" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("X-Session-Token"); got != "resolve-session-token" {
			t.Fatalf("X-Session-Token = %q, want %q", got, "resolve-session-token")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"session-resolve-1","active":true,"identity":{"id":"identity-resolve-1","traits":{"email":"resolve-session@example.com"}}}`))
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", server.URL, "http://unused", "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	sessionID, err := handler.ResolveKratosSessionID(context.Background(), "resolve-session-token", "")
	if err != nil {
		t.Fatalf("ResolveKratosSessionID returned error: %v", err)
	}
	if sessionID != "session-resolve-1" {
		t.Fatalf("sessionID = %q, want %q", sessionID, "session-resolve-1")
	}
}

func TestFindKratosIdentityIDByEmail(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/admin/identities" {
			http.NotFound(w, r)
			return
		}
		if got := r.URL.Query().Get("credentials_identifier"); got != "resolve@example.com" {
			t.Fatalf("credentials_identifier = %q, want %q", got, "resolve@example.com")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"identity-by-email-1","traits":{"email":"resolve@example.com"}}]`))
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	identityID, err := handler.FindKratosIdentityIDByEmail(context.Background(), "resolve@example.com")
	if err != nil {
		t.Fatalf("FindKratosIdentityIDByEmail returned error: %v", err)
	}
	if identityID != "identity-by-email-1" {
		t.Fatalf("identityID = %q, want %q", identityID, "identity-by-email-1")
	}
}

func TestFindKratosIdentityIDByEmailNotFound(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/admin/identities" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	_, err := handler.FindKratosIdentityIDByEmail(context.Background(), "notfound@example.com")
	if err == nil {
		t.Fatalf("expected not found error, got nil")
	}
	if !IsKratosIdentityUnmappedError(err) {
		t.Fatalf("expected unmapped error, got %v", err)
	}
}

func TestUpdateKratosEmailByIdentityIDFallbackToPut(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPatch:
			w.WriteHeader(http.StatusMethodNotAllowed)
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"identity-email-1","schema_id":"default","state":"active","traits":{"email":"old@example.com"}}`))
		case http.MethodPut:
			var payload map[string]any
			if err := json.UnmarshalRead(r.Body, &payload); err != nil {
				t.Fatalf("Decode payload failed: %v", err)
			}
			traits, ok := payload["traits"].(map[string]any)
			if !ok {
				t.Fatalf("traits missing in update payload")
			}
			if traits["email"] != "new@example.com" {
				t.Fatalf("traits.email = %v, want %q", traits["email"], "new@example.com")
			}
			w.WriteHeader(http.StatusOK)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	if err := handler.UpdateKratosEmailByIdentityID(context.Background(), "identity-email-1", "new@example.com"); err != nil {
		t.Fatalf("UpdateKratosEmailByIdentityID returned error: %v", err)
	}
}

func TestUpdateKratosEmailByIdentityIDConflict(t *testing.T) {
	t.Parallel()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPatch {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusConflict)
		_, _ = w.Write([]byte(`{"error":{"reason":"A user with this email already exists."}}`))
	}))
	defer server.Close()

	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

	err := handler.UpdateKratosEmailByIdentityID(context.Background(), "identity-email-2", "dup@example.com")
	if err == nil {
		t.Fatalf("expected conflict error, got nil")
	}
	if !IsKratosIdentityConflictError(err) {
		t.Fatalf("expected conflict error, got %v", err)
	}
}

func TestKratosPasswordVerificationRevokesNativeSessionWithoutWhoami(t *testing.T) {
	calls := make(chan string, 4)
	kratos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Method + " " + r.URL.Path
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/self-service/login/api":
			_, _ = io.WriteString(w, `{"id":"verification-flow"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/self-service/login":
			_, _ = io.WriteString(w, `{"session_token":"temporary-token","session":{"id":"password-session","authenticator_assurance_level":"aal1"}}`)
		case r.Method == http.MethodDelete && r.URL.Path == "/admin/sessions/password-session":
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	defer kratos.Close()
	handler := NewSessionHandler(nil, "")
	handler.ConfigureIdentityProvider("kratos", kratos.URL, kratos.URL, "", "", false, false, time.Second, nil)
	if err := handler.VerifyKratosPassword(t.Context(), "fixture@example.test", "fixture-password"); err != nil {
		t.Fatal(err)
	}
	close(calls)
	var requests []string
	for call := range calls {
		requests = append(requests, call)
	}
	if len(requests) != 3 || requests[2] != "DELETE /admin/sessions/password-session" {
		t.Fatalf("unexpected temporary session cleanup requests: %v", requests)
	}
}

func TestKratosAdminSessionUsesExactIdentityAndExpiry(t *testing.T) {
	const id = "existing-session"
	for _, tc := range []struct {
		name, body string
		status     int
		want       bool
	}{
		{"active", `{"id":"existing-session","active":true,"expires_at":"2099-01-01T00:00:00Z","identity":{"id":"expected-owner"}}`, http.StatusOK, true},
		{"different owner", `{"id":"existing-session","active":true,"expires_at":"2099-01-01T00:00:00Z","identity":{"id":"different-owner"}}`, http.StatusOK, false},
		{"inactive", `{"id":"existing-session","active":false,"expires_at":"2099-01-01T00:00:00Z","identity":{"id":"expected-owner"}}`, http.StatusOK, false},
		{"expired", `{"id":"existing-session","active":true,"expires_at":"2000-01-01T00:00:00Z","identity":{"id":"expected-owner"}}`, http.StatusOK, false},
		{"missing", "", http.StatusNotFound, false},
		{"invalid response", "invalid", http.StatusOK, false},
		{"response exceeds size limit", strings.Repeat(" ", (1<<20)+1), http.StatusOK, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/admin/sessions/"+id || r.URL.Query().Get("expand") != "Identity" {
					http.Error(w, "unexpected session query", http.StatusBadRequest)
					return
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			handler := &SessionHandler{KratosAdminURL: provider.URL, KratosHTTPClient: provider.Client()}
			if got := handler.IsKratosSessionActive(t.Context(), "expected-owner", id); got != tc.want {
				t.Errorf("session active = %v, want %v", got, tc.want)
			}
			provider.Close()
			if handler.IsKratosSessionActive(t.Context(), "expected-owner", id) {
				t.Error("admitted session while provider was unavailable")
			}
		})
	}
	var missing *SessionHandler
	if missing.IsKratosSessionActive(t.Context(), "expected-owner", id) {
		t.Fatal("admitted session without a provider")
	}
}

func TestKratosPasswordVerificationRejectsIncompleteNativeLogin(t *testing.T) {
	for _, tc := range []struct {
		name, body string
	}{
		{"invalid JSON", "invalid"},
		{"missing session token", `{"session":{"id":"no-token"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kratos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/self-service/login/api":
					_, _ = io.WriteString(w, `{"id":"verification-flow"}`)
				case "/self-service/login":
					_, _ = io.WriteString(w, tc.body)
				default:
					t.Errorf("failed login attempted cleanup: %s", r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer kratos.Close()
			handler := NewSessionHandler(nil, "")
			handler.ConfigureIdentityProvider("kratos", kratos.URL, kratos.URL, "", "", false, false, time.Second, nil)
			if err := handler.VerifyKratosPassword(t.Context(), "fixture@example.test", "fixture-password"); err == nil {
				t.Fatal("accepted a missing or malformed native session")
			}
		})
	}
}
