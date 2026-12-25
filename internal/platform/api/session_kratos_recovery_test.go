package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func recoveryTestHandler(t *testing.T, handler http.HandlerFunc) *SessionHandler {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	s := NewSessionHandler(nil, "")
	s.ConfigureIdentityProvider("kratos", server.URL, server.URL, "", "", true, true, 5*time.Second, nil)
	return s
}

func TestCreateKratosRecovery(t *testing.T) {
	const flow = "5a4f1c1e-8f38-4d6e-9a1c-0c8b6ad0a001"
	s := recoveryTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || r.URL.Path != "/admin/recovery/code" || !strings.Contains(string(body), `"expires_in":"30m0s"`) {
			t.Errorf("%s %s %s", r.Method, r.URL.Path, body)
		}
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"recovery_link":"https://toolbox.example.com/user/recovery?flow=`+flow+`","recovery_code":"123456","expires_at":"2026-12-25T10:00:00Z"}`)
	})
	recovery, err := s.CreateKratosRecovery(t.Context(), "identity", 30*time.Minute)
	if err != nil || recovery.FlowID != flow || recovery.Code != "123456" || !strings.HasSuffix(recovery.Link, flow) || recovery.ExpiresAt.IsZero() {
		t.Fatalf("recovery = %+v, %v", recovery, err)
	}
	if _, err := s.CreateKratosRecovery(t.Context(), " ", time.Minute); !IsKratosInvalidInputError(err) {
		t.Fatalf("empty identity: %v", err)
	}
}

// What Kratos answers here is a credential, so no error may quote it.
func TestKratosRecoveryErrorsQuoteNoAnswer(t *testing.T) {
	for _, tt := range []struct {
		status int
		body   string
		is     func(error) bool
	}{
		{http.StatusCreated, `{"recovery_code":"123456"}`, IsIdentityProviderUnavailableError},
		{http.StatusCreated, `{"recovery_link":"https://x.example/?flow=secret-flow"}`, IsIdentityProviderUnavailableError},
		{http.StatusCreated, `{"recovery_code":123456,"recovery_link":"secret-flow"`, IsIdentityProviderUnavailableError},
		{http.StatusOK, `{"recovery_code":"123456"}`, IsKratosInvalidInputError},
		{http.StatusBadRequest, `secret-flow`, IsKratosInvalidInputError},
		{http.StatusNotFound, `secret-flow`, IsKratosIdentityUnmappedError},
		{http.StatusInternalServerError, `secret-flow 123456`, IsIdentityProviderUnavailableError},
	} {
		s := recoveryTestHandler(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tt.status)
			_, _ = io.WriteString(w, tt.body)
		})
		_, err := s.CreateKratosRecovery(t.Context(), "identity", time.Minute)
		if !tt.is(err) || strings.Contains(err.Error(), "123456") || strings.Contains(err.Error(), "secret-flow") {
			t.Errorf("%d %s: %v", tt.status, tt.body, err)
		}
	}
}

func TestWithdrawKratosVerificationNeedsTheAddress(t *testing.T) {
	s := recoveryTestHandler(t, func(http.ResponseWriter, *http.Request) { t.Error("Kratos was asked") })
	for _, account := range []KratosRecoveryAccount{{}, {IdentityID: "identity", Email: "a@example.com", addressIndex: -1}} {
		if err := s.WithdrawKratosVerification(t.Context(), account); !IsKratosInvalidInputError(err) {
			t.Errorf("%+v: %v", account, err)
		}
	}
}
