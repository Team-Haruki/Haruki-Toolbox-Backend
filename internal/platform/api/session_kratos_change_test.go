package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Kratos answers 409 when it stores two changes of an identity at the same time.
func TestChangeOfAnIdentityThatCollides(t *testing.T) {
	for name, change := range map[string]func(ctx context.Context, s *SessionHandler) error{
		"password": func(ctx context.Context, s *SessionHandler) error {
			_, err := s.UpdateKratosPasswordByIdentityID(ctx, "identity-1", "new passphrase")
			return err
		},
		"address": func(ctx context.Context, s *SessionHandler) error {
			_, err := s.UpdateKratosEmailByIdentityID(ctx, "identity-1", "new@example.com")
			return err
		},
		"removal": func(ctx context.Context, s *SessionHandler) error {
			return s.RemoveKratosSignInMethods(ctx, "identity-1", []string{"password"})
		},
		"verification": func(ctx context.Context, s *SessionHandler) error {
			return s.SetKratosVerification(ctx, KratosRecoveryAccount{IdentityID: "identity-1", Email: "a@example.com"}, true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			var conflicts, asked atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch || r.URL.Path != "/admin/identities/identity-1" {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
				}
				if asked.Add(1) <= conflicts.Load() {
					w.WriteHeader(http.StatusConflict)
				}
				_, _ = w.Write([]byte(`{}`))
			}))
			defer server.Close()
			handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
			handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

			conflicts.Store(2)
			if err := change(t.Context(), handler); err != nil || asked.Load() != 3 {
				t.Fatalf("after two collisions: asked %d times, %v", asked.Load(), err)
			}
			conflicts.Store(100)
			asked.Store(0)
			if err := change(t.Context(), handler); !IsKratosIdentityConflictError(err) || asked.Load() != kratosCollisionTries {
				t.Fatalf("always a conflict: asked %d times, %v", asked.Load(), err)
			}
		})
	}
}

func TestKratosChangeKeep(t *testing.T) {
	previous := kratosKeepLimit
	kratosKeepLimit = 300 * time.Millisecond
	t.Cleanup(func() { kratosKeepLimit = previous })

	const other = "the hash of another password"
	var writes, ended, looks atomic.Int32
	var written atomic.Value                                              // the hash of the last PATCH
	var answer func(hash string, writes int32) (status int, entry string) // to a look
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPatch:
			body, _ := io.ReadAll(r.Body)
			_, hash, _ := strings.Cut(string(body), `"hashed_password":"`)
			hash, _, _ = strings.Cut(hash, `"`)
			written.Store(hash)
			writes.Add(1)
			_, _ = w.Write([]byte(`{}`))
		case http.MethodDelete:
			ended.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			if r.URL.RawQuery != "include_credential=password" {
				t.Errorf("asked for %s", r.URL)
			}
			looks.Add(1)
			status, entry := answer(written.Load().(string), writes.Load())
			w.WriteHeader(status)
			_, _ = io.WriteString(w, `{"id":"identity-1","credentials":{"password":`+entry+`}}`)
		}
	}))
	t.Cleanup(server.Close)
	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)
	config := func(hash string) string { return `{"config":{"hashed_password":"` + hash + `"}}` }

	for name, test := range map[string]struct {
		answer      func(hash string, writes int32) (int, string)
		endSessions bool
		wantWrites  int32
		wantErr     bool
	}{
		"lasts": {func(hash string, _ int32) (int, string) { return 200, config(hash) }, true, 1, false},
		"undone once": {func(hash string, n int32) (int, string) {
			return 200, config(map[bool]string{true: other, false: hash}[n == 1])
		}, true, 2, false},
		"undone, sessions remain": {func(hash string, n int32) (int, string) {
			return 200, config(map[bool]string{true: other, false: hash}[n == 1])
		}, false, 2, false},
		"the entry was taken away": {func(hash string, n int32) (int, string) {
			return 200, map[bool]string{true: `{}`, false: config(hash)}[n == 1]
		}, true, 2, false},
		"undone all the time":    {func(string, int32) (int, string) { return 200, config(other) }, true, 0, true},
		"Kratos does not answer": {func(string, int32) (int, string) { return 503, `{}` }, true, 1, true},
		"the answer is no text": {func(hash string, _ int32) (int, string) {
			return 200, `{"config":{"hashed_password":["` + hash + `"]}}`
		}, true, 1, true},
		"a second entry": {func(hash string, _ int32) (int, string) {
			return 200, `{"identifiers":["a@example.com","b@example.com"],"config":{"hashed_password":"` + hash + `"}}`
		}, true, 1, true},
		"the answer is no valid JSON": {func(hash string, _ int32) (int, string) { return 200, `"` + hash }, true, 1, true},
	} {
		t.Run(name, func(t *testing.T) {
			writes.Store(0)
			ended.Store(0)
			looks.Store(0)
			answer = test.answer
			// The time of the request ends as soon as the change is stored.
			ctx, cancel := context.WithCancel(t.Context())
			change, err := handler.UpdateKratosPasswordByIdentityID(ctx, "identity-1", "new passphrase")
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			err = change.Keep(ctx, 20*time.Millisecond, test.endSessions)
			if (err != nil) != test.wantErr {
				t.Fatalf("error = %v", err)
			}
			if err != nil && (strings.Contains(err.Error(), other) || strings.Contains(err.Error(), written.Load().(string))) {
				t.Fatalf("the error quotes a hash: %v", err)
			}
			if name == "undone all the time" {
				if writes.Load() < 3 || ended.Load() < 2 {
					t.Fatalf("gave up after %d writes, sessions ended %d times", writes.Load(), ended.Load())
				}
				return
			}
			// The sessions end with every look, for a sign-in that was running.
			wantEnded := looks.Load()
			if test.wantErr || !test.endSessions {
				wantEnded = 0
			}
			if writes.Load() != test.wantWrites || ended.Load() != wantEnded {
				t.Fatalf("%d writes, want %d; sessions ended %d times, want %d", writes.Load(), test.wantWrites, ended.Load(), wantEnded)
			}
		})
	}
}

func TestNewAddressIsTheOnlyNameToSignInWith(t *testing.T) {
	for names, wantErr := range map[string]bool{
		``:                     false, // no password entry
		`"new@example.com"`:    false,
		`"New@Example.com"`:    false,
		`"former@example.com"`: true,
		`"former@example.com"," new@example.com"`: true,
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"id":"identity-1","traits":{"email":"new@example.com"},"credentials":{"password":{"identifiers":[`+names+`]}}}`)
		}))
		t.Cleanup(server.Close)
		handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
		handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)
		change, err := handler.UpdateKratosEmailByIdentityID(t.Context(), "identity-1", "new@example.com")
		if err != nil {
			t.Fatal(err)
		}
		if err := change.Keep(t.Context(), 10*time.Millisecond, false); (err != nil) != wantErr {
			t.Errorf("with the names %s: %v", names, err)
		}
	}
}
