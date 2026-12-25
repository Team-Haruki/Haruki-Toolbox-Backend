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

func TestKratosChangeKeep(t *testing.T) {
	previous := kratosKeepLimit
	kratosKeepLimit = 300 * time.Millisecond
	t.Cleanup(func() { kratosKeepLimit = previous })

	const other = "the hash of another password"
	var writes, ended atomic.Int32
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
		wantEnded   int32
		wantErr     bool
	}{
		"lasts": {func(hash string, _ int32) (int, string) { return 200, config(hash) }, true, 1, 0, false},
		"undone once": {func(hash string, n int32) (int, string) {
			return 200, config(map[bool]string{true: other, false: hash}[n == 1])
		}, true, 2, 1, false},
		"undone, sessions remain": {func(hash string, n int32) (int, string) {
			return 200, config(map[bool]string{true: other, false: hash}[n == 1])
		}, false, 2, 0, false},
		"the entry was taken away": {func(hash string, n int32) (int, string) {
			return 200, map[bool]string{true: `{}`, false: config(hash)}[n == 1]
		}, true, 2, 1, false},
		"undone all the time":    {func(string, int32) (int, string) { return 200, config(other) }, true, 0, 0, true},
		"Kratos does not answer": {func(string, int32) (int, string) { return 503, `{}` }, true, 1, 0, true},
		"the answer is no text": {func(hash string, _ int32) (int, string) {
			return 200, `{"config":{"hashed_password":["` + hash + `"]}}`
		}, true, 1, 0, true},
		"the answer is no valid JSON": {func(hash string, _ int32) (int, string) { return 200, `"` + hash }, true, 1, 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			writes.Store(0)
			ended.Store(0)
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
			if writes.Load() != test.wantWrites || ended.Load() != test.wantEnded {
				t.Fatalf("%d writes, want %d; sessions ended %d times, want %d", writes.Load(), test.wantWrites, ended.Load(), test.wantEnded)
			}
		})
	}
}
