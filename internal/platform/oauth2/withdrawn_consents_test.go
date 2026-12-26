package oauth2

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type fixedWithdrawal struct {
	at     time.Time
	err    error
	marked [][3]string
}

func (f *fixedWithdrawal) MarkConsentsWithdrawn(_ context.Context, subject, clientID, consentRequestID string, _ time.Time) error {
	f.marked = append(f.marked, [3]string{subject, clientID, consentRequestID})
	return f.err
}

func (f *fixedWithdrawal) ConsentsWithdrawnAt(context.Context, string, string, string) (time.Time, error) {
	return f.at, f.err
}

func TestWithdrawnConsent(t *testing.T) {
	const answer = `{"active":true,"sub":"user-1","client_id":"app-1","ext":`
	at := time.UnixMilli(2000)
	for _, tc := range []struct {
		name, introspection string
		status              int
		withdrawal          fixedWithdrawal
		consent             string
		withdrawn, fails    bool
	}{
		{"given before", answer + `{"granted_at":1999,"consent_request_id":"c-1"}}`, 200, fixedWithdrawal{at: at}, "c-1", true, false},
		{"given in the same millisecond", answer + `{"granted_at":2000,"consent_request_id":"c-1"}}`, 200, fixedWithdrawal{at: at}, "c-1", true, false},
		{"given again afterwards", answer + `{"granted_at":2001,"consent_request_id":"c-1"}}`, 200, fixedWithdrawal{at: at}, "c-1", false, false},
		{"never withdrawn", answer + `{"granted_at":1999,"consent_request_id":"c-1"}}`, 200, fixedWithdrawal{}, "c-1", false, false},
		{"without a time", answer + `{"uid":"1"}}`, 200, fixedWithdrawal{at: at}, "", true, false},
		{"with an odd time and name", answer + `{"granted_at":"soon","consent_request_id":7}}`, 200, fixedWithdrawal{at: at}, "", true, false},
		{"no session at all", `{"active":true,"sub":"user-1","client_id":"app-1"}`, 200, fixedWithdrawal{at: at}, "", true, false},
		{"revoked at Hydra already", `{"active":false}`, 200, fixedWithdrawal{at: at}, "", false, false},
		{"Hydra does not answer", `{}`, 500, fixedWithdrawal{}, "", false, true},
		{"the record does not answer", answer + `{"granted_at":1999}}`, 200, fixedWithdrawal{err: errors.New("down")}, "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hydra := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.introspection)
			}))
			defer hydra.Close()
			config := NewHydraConfig(HydraConfigOptions{Provider: "hydra", AdminURL: hydra.URL, PublicURL: hydra.URL, RequestTimeout: 5 * time.Second, Withdrawals: &tc.withdrawal})
			consent, withdrawn, err := config.WithdrawnConsent(t.Context(), "token")
			if consent != tc.consent || withdrawn != tc.withdrawn || (err != nil) != tc.fails {
				t.Errorf("consent %q, withdrawn %t, %v", consent, withdrawn, err)
			}
		})
	}
}

func TestWithdrawalsAreOptional(t *testing.T) {
	config := NewHydraConfig(HydraConfigOptions{Provider: "hydra"})
	if err := config.MarkConsentsWithdrawn(t.Context(), "user-1", "", ""); err != nil {
		t.Error(err)
	}
	if _, withdrawn, err := config.WithdrawnConsent(t.Context(), "token"); withdrawn || err != nil {
		t.Errorf("withdrawn %t, %v", withdrawn, err)
	}
	record := &fixedWithdrawal{err: errors.New("down")}
	config = NewHydraConfig(HydraConfigOptions{Provider: "hydra", Withdrawals: record})
	if err := config.MarkConsentsWithdrawn(t.Context(), "user-1", "app-1", ""); err == nil || len(record.marked) != 1 || record.marked[0] != [3]string{"user-1", "app-1", ""} {
		t.Errorf("marked %v, %v", record.marked, err)
	}
}
