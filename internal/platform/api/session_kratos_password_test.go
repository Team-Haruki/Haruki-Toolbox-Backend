package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	json "encoding/json/v2"

	"golang.org/x/crypto/bcrypt"
	"gopkg.in/yaml.v3"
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
				if r.Method != http.MethodGet || r.URL.Path != "/admin/identities/"+id || r.URL.RawQuery != "include_credential=password&include_credential=webauthn" {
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

// Kratos makes an entry for security keys with every identity that has an
// address, and leaves one behind when somebody begins to add a key.
func TestKratosSignInMethodsNeedAKeyInTheEntry(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		entry string
		want  []string
		err   bool
	}{
		"a key":                     {`{"config":{"credentials":[{"id":"secret","public_key":"secret"}],"user_handle":"AAAA"}}`, []string{"totp", "webauthn"}, false},
		"two keys":                  {`{"config":{"credentials":[{"id":"a"},{"id":"b"}]}}`, []string{"totp", "webauthn"}, false},
		"entry for the address":     {`{"config":{}}`, []string{"totp"}, false},
		"began to add a key":        {`{"config":{"user_handle":"AAAA"}}`, []string{"totp"}, false},
		"no keys":                   {`{"config":{"credentials":[],"user_handle":"AAAA"}}`, []string{"totp"}, false},
		"keys are null":             {`{"config":{"credentials":null}}`, []string{"totp"}, false},
		"entry without content":     {`{"type":"webauthn"}`, nil, true},
		"content is null":           {`{"config":null}`, nil, true},
		"keys are not a list":       {`{"config":{"credentials":"secret"}}`, nil, true},
		"a key is not what it says": {`{"config":{"credentials":["secret"]}}`, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = io.WriteString(w, `{"id":"identity-1","credentials":{"totp":{},"password":{"config":{}},"webauthn":`+test.entry+`}}`)
			}))
			defer server.Close()
			handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
			handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

			got, err := handler.KratosSignInMethods(t.Context(), "identity-1")
			if !slices.Equal(got, test.want) || (err != nil) != test.err {
				t.Fatalf("methods = %q, %v; want %q, error %v", got, err, test.want, test.err)
			}
			if err != nil && strings.Contains(err.Error(), "secret") {
				t.Fatalf("the error quotes the entry: %v", err)
			}
		})
	}
}

func TestKratosSignIn(t *testing.T) {
	t.Parallel()
	yes, no := true, false
	for name, test := range map[string]struct {
		answer    string
		methods   []string
		providers []string
		verified  *bool
		err       bool
	}{
		"password and providers": {
			`{"id":"identity-1","traits":{"email":"a@example.test"},"verifiable_addresses":[{"value":"a@example.test","verified":true}],
			"credentials":{"password":{"config":{"hashed_password":"secret"}},"oidc":{"identifiers":["google:secret:1","apple:secret","google:secret:2"]}}}`,
			[]string{"oidc", "password"}, []string{"apple", "google"}, &yes, false,
		},
		"nothing set, not verified": {
			`{"id":"identity-1","traits":{"email":"a@example.test"},"verifiable_addresses":[{"value":"a@example.test","verified":false}],"credentials":{"password":{"config":{}}}}`,
			nil, nil, &no, false,
		},
		"address of somebody else": {
			`{"id":"identity-1","traits":{"email":"a@example.test"},"verifiable_addresses":[{"value":"b@example.test","verified":true}],"credentials":{}}`,
			nil, nil, nil, false,
		},
		"another identity":  {`{"id":"identity-2","credentials":{}}`, nil, nil, nil, true},
		"unreadable entry":  {`{"id":"identity-1","credentials":{"password":{}}}`, nil, nil, nil, true},
		"unreadable traits": {`{"id":"identity-1","traits":"secret","credentials":{}}`, nil, nil, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, test.answer) }))
			defer server.Close()
			handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
			handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)
			got, err := handler.KratosSignIn(t.Context(), "identity-1")
			if (err != nil) != test.err {
				t.Fatalf("err = %v, want one: %v", err, test.err)
			}
			if strings.Contains(fmt.Sprintf("%+v %v", got, err), "secret") {
				t.Fatalf("more than the names is returned: %+v %v", got, err)
			}
			if err != nil {
				return
			}
			if !slices.Equal(got.Methods, test.methods) || !slices.Equal(got.Providers, test.providers) ||
				(got.EmailVerified == nil) != (test.verified == nil) || got.EmailVerified != nil && *got.EmailVerified != *test.verified {
				t.Fatalf("sign-in = %+v", got)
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

func TestUpdateKratosPasswordReplacesTheEntry(t *testing.T) {
	t.Parallel()
	longest := strings.Repeat("密", 24) // 72 bytes
	for name, test := range map[string]struct {
		password string
		status   int
		asked    int
		err      func(error) bool
	}{
		"changed":          {"new passphrase ", 200, 1, nil},
		"72 bytes":         {longest, 200, 1, nil},
		"73 bytes":         {longest + "x", 200, 0, IsKratosInvalidInputError},
		"25 characters":    {longest + "密", 200, 0, IsKratosInvalidInputError},
		"nothing":          {" ", 200, 0, IsKratosInvalidInputError},
		"no such identity": {"new passphrase ", 404, 1, IsKratosIdentityUnmappedError},
		"refused":          {"new passphrase ", 400, 1, IsKratosInvalidInputError},
		"no PATCH":         {"new passphrase ", 405, 1, IsKratosInvalidInputError},
		"no content":       {"new passphrase ", 204, 1, IsKratosInvalidInputError},
		"broken":           {"new passphrase ", 503, 1, IsIdentityProviderUnavailableError},
	} {
		t.Run(name, func(t *testing.T) {
			var bodies []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPatch || r.URL.Path != "/admin/identities/identity-1" {
					t.Errorf("asked for %s %s", r.Method, r.URL)
				}
				body, _ := io.ReadAll(r.Body)
				bodies = append(bodies, string(body))
				w.WriteHeader(test.status)
				if test.status != http.StatusNoContent {
					_, _ = w.Write(body) // an answer that repeats what it got
				}
			}))
			defer server.Close()
			handler := NewSessionHandler(newSessionTestRedisClient(t), "local-sign-key")
			handler.ConfigureIdentityProvider("kratos", "http://unused", server.URL, "X-Session-Token", "ory_kratos_session", true, true, 2*time.Second, nil)

			_, err := handler.UpdateKratosPasswordByIdentityID(context.Background(), " identity-1", test.password)
			if (err == nil) != (test.err == nil) || (err != nil && !test.err(err)) {
				t.Fatalf("error = %v", err)
			}
			if err != nil && (strings.Contains(err.Error(), "密") || strings.Contains(err.Error(), "passphrase") || strings.Contains(err.Error(), "$2a$")) {
				t.Fatalf("the error quotes the password or its hash: %v", err)
			}
			if len(bodies) != test.asked {
				t.Fatalf("%d requests, want %d", len(bodies), test.asked)
			}
			if test.asked == 0 {
				return
			}
			var operations []struct {
				Op    string            `json:"op"`
				Path  string            `json:"path"`
				Value map[string]string `json:"value"`
			}
			if err := json.Unmarshal([]byte(bodies[0]), &operations); err != nil || len(operations) != 1 {
				t.Fatalf("%v in %s", err, bodies[0])
			}
			got := operations[0]
			if got.Op != "replace" || got.Path != "/credentials/password/config" || len(got.Value) != 1 {
				t.Fatalf("the request does not replace the whole entry: %+v", got)
			}
			if err := bcrypt.CompareHashAndPassword([]byte(got.Value["hashed_password"]), []byte(test.password)); err != nil {
				t.Fatalf("the hash is not one of the password: %v", err)
			}
			if strings.Contains(bodies[0], test.password) {
				t.Fatal("the password itself is sent")
			}
		})
	}
}

func TestKratosPasswordCostFollowsKratos(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("../../../external/kratos/kratos.yml")
	if err != nil {
		t.Fatal(err)
	}
	var config struct {
		Hashers struct {
			Algorithm string `yaml:"algorithm"`
			Bcrypt    struct {
				Cost int `yaml:"cost"`
			} `yaml:"bcrypt"`
		} `yaml:"hashers"`
	}
	if err := yaml.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	if config.Hashers.Algorithm != "bcrypt" || config.Hashers.Bcrypt.Cost != kratosPasswordCost {
		t.Fatalf("kratos.yml hashes with %+v, the back end with bcrypt and a cost of %d", config.Hashers, kratosPasswordCost)
	}
}
