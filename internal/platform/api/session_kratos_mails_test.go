package api

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestKratosMails(t *testing.T) {
	s := recoveryTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/admin/identities/identity":
			_, _ = io.WriteString(w, `{"id":"identity","traits":{"email":"Some.Body+x@Example.com"}}`)
		case "/admin/identities/no-address":
			_, _ = io.WriteString(w, `{"id":"no-address","traits":{}}`)
		case "/admin/courier/messages":
			if query := r.URL.Query(); query.Get("recipient") != "some.body+x@example.com" || query.Get("page_size") != "7" || len(query) != 2 {
				t.Errorf("query = %v", query)
			}
			_, _ = io.WriteString(w, `[{"id":"1","status":"sent","type":"email","recipient":"some.body+x@example.com","body":"123456","subject":"123456",
				"template_type":"verification_code_valid","channel":"email","send_count":1,"created_at":"2027-01-01T10:00:00Z","updated_at":"2027-01-01T10:00:01Z"}]`)
		default:
			t.Errorf("asked for %s", r.URL.Path)
		}
	})
	address, mails, err := s.KratosMails(t.Context(), "identity", 7)
	want := KratosMail{Template: "verification_code_valid", Status: "sent", CreatedAt: time.Date(2027, 1, 1, 10, 0, 0, 0, time.UTC)}
	if err != nil || address != "some.body+x@example.com" || len(mails) != 1 || mails[0] != want {
		t.Errorf("mails = %q %+v, %v", address, mails, err)
	}
	// Without an address the query would match the mails of everybody.
	if address, mails, err := s.KratosMails(t.Context(), "no-address", 7); err != nil || address != "" || len(mails) != 0 {
		t.Errorf("without an address: %q %+v, %v", address, mails, err)
	}
	if _, _, err := s.KratosMails(t.Context(), "", 7); !IsKratosInvalidInputError(err) {
		t.Errorf("without an identity: %v", err)
	}
}

// The address is in the URL of the question, and in the answer.
func TestKratosMailErrorsNameNoAddress(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"a refusal": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, "no mails of somebody@example.com")
		},
		"half an answer": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `[{"recipient":"somebody@example.com",`)
		},
		"another answer":    func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, `{"somebody@example.com":1}`) },
		"a lost connection": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
	} {
		s := recoveryTestHandler(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/admin/courier/messages" {
				answer(w, r)
				return
			}
			_, _ = io.WriteString(w, `{"id":"identity","traits":{"email":"somebody@example.com"}}`)
		})
		_, mails, err := s.KratosMails(t.Context(), "identity", 7)
		if !IsIdentityProviderUnavailableError(err) || len(mails) != 0 {
			t.Errorf("%s: %+v, %v", name, mails, err)
		}
		if err != nil && (strings.Contains(err.Error(), "somebody") || strings.Contains(err.Error(), "example.com")) {
			t.Errorf("%s: the error names the address: %v", name, err)
		}
	}
}
