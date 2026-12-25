package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestKratosIdentityHasPassword(t *testing.T) {
	t.Parallel()

	const hash = "$2a$12$secretsecretsecretsecret"
	const id = "0c9a4a64-0b62-4d9a-8a0c-1c9c3f1f2b11"
	entry := func(content string) string {
		return `{"id":"` + id + `","traits":{"email":"a@example.com"},"credentials":{"oidc":{"type":"oidc"},"password":{"type":"password","identifiers":["a@example.com"]` + content + `}}}`
	}
	for name, test := range map[string]struct {
		status int
		answer string
		want   bool
		err    bool
	}{
		"hash":                       {200, entry(`,"config":{"hashed_password":"` + hash + `"}`), true, false},
		"hash kept somewhere else":   {200, entry(`,"config":{"use_password_migration_hook":true}`), true, false},
		"entry for the address only": {200, entry(`,"config":{}`), false, false},
		"empty hash":                 {200, entry(`,"config":{"hashed_password":""}`), false, false},
		"no entry":                   {200, `{"id":"` + id + `","credentials":{"oidc":{"type":"oidc"}}}`, false, false},
		"no sign-in methods":         {200, `{"id":"` + id + `"}`, false, false},

		"entry without content":   {200, entry(``), false, true},
		"content is null":         {200, entry(`,"config":null`), false, true},
		"content is a text":       {200, entry(`,"config":"` + hash + `"`), false, true},
		"hash is null":            {200, entry(`,"config":{"hashed_password":null}`), false, true},
		"hash is a list":          {200, entry(`,"config":{"hashed_password":["` + hash + `"]}`), false, true},
		"two hashes":              {200, entry(`,"config":{"hashed_password":"` + hash + `","hashed_password":""}`), false, true},
		"mark is a text":          {200, entry(`,"config":{"use_password_migration_hook":"` + hash + `"}`), false, true},
		"cut off":                 {200, strings.TrimSuffix(entry(`,"config":{"hashed_password":"`+hash+`"}`), "}}}"), false, true},
		"another identity":        {200, strings.Replace(entry(`,"config":{}`), id, "another", 1), false, true},
		"nothing in it":           {200, `{}`, false, true},
		"no such identity":        {404, `{"error":{"code":404}}`, false, true},
		"refused, with the entry": {400, entry(`,"config":{"hashed_password":"` + hash + `"}`), false, true},
		"broken, with the entry":  {500, entry(`,"config":{"hashed_password":"` + hash + `"}`), false, true},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodGet || r.URL.Path != "/admin/identities/"+id || r.URL.RawQuery != "include_credential=password" {
					t.Errorf("asked for %s %s", r.Method, r.URL)
				}
				if body, _ := io.ReadAll(r.Body); len(body) != 0 {
					t.Errorf("the question has a body: %s", body)
				}
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.answer)
			}))
			defer server.Close()
			handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
			handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

			got, err := handler.KratosIdentityHasPassword(context.Background(), " "+id)
			if got != test.want || (err != nil) != test.err {
				t.Fatalf("has a password = %v, %v; want %v, error %v", got, err, test.want, test.err)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatalf("the error quotes the entry: %v", err)
			}
		})
	}
}

func TestKratosIdentityHasPasswordNeedsKratos(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
	for _, address := range []string{"", server.URL} {
		handler.ConfigureIdentityProvider("kratos", "http://unused", address, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)
		if got, err := handler.KratosIdentityHasPassword(context.Background(), "id"); err == nil || got {
			t.Fatalf("Kratos at %q: %v, %v; want an error", address, got, err)
		}
	}
	if got, err := handler.KratosIdentityHasPassword(context.Background(), " "); err == nil || got {
		t.Fatalf("empty identity = %v, %v; want an error", got, err)
	}
}
