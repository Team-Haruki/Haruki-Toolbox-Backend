//go:build identity_e2e

// End to end test of the identity stack: real PostgreSQL, Redis, Kratos, Hydra and Oathkeeper
// with the repository's configuration, the identity ingress in front of them, and the backend
// built from this tree.
//
//	external/e2e/stack.sh up
//	go test -tags identity_e2e -count=1 ./internal/e2e
//	external/e2e/stack.sh down
//
// There is no frontend and no real browser: the tests keep a cookie jar, follow redirects and
// send the requests the frontend's pages would send. What only a browser does (SameSite, CORS,
// passkeys) is not covered.
package e2e

import (
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// identityStack is the running stack, as external/e2e/.env describes it.
type identityStack struct {
	frontend, api, auth string // public origins; nothing serves the frontend
	backend, hydraAdmin string // direct addresses, not reachable for a browser in production
	relay               string // the same; the ingress' listener for the identity services
	mailbox             string // Mailpit
	hosts               map[string]string
	// What the backend was started with; some expectations depend on it.
	enforceFreshLogin, rememberLogin, loginTransactions, linkedLogout bool
	enforceOrigin                                                     bool // of the ingress
	// The clients that the backend takes for our own when they have a secret.
	firstPartyClients []string
}

var stack *identityStack

// direct sends the requests to the addresses above that are not public.
var direct = &http.Client{Timeout: 5 * time.Second}

func TestMain(m *testing.M) {
	var err error
	if stack, err = loadStack("../../external/e2e/.env"); err == nil {
		err = stack.waitUntilReady(time.Minute)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "identity stack:", err, "(start it with external/e2e/stack.sh up)")
		os.Exit(1)
	}
	os.Exit(m.Run())
}

func loadStack(path string) (*identityStack, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	for line := range strings.Lines(string(content)) {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		env[key] = value
	}
	hostOf := func(origin string) string { return strings.TrimPrefix(origin, "https://") }
	return &identityStack{
		frontend:   env["FRONTEND_PUBLIC_URL"],
		api:        env["BACKEND_PUBLIC_BASE_URL"],
		auth:       env["KRATOS_PUBLIC_BASE_URL"],
		backend:    "http://127.0.0.1:" + env["BACKEND_PORT"],
		hydraAdmin: "http://127.0.0.1:" + env["E2E_HYDRA_ADMIN_PORT"],
		relay:      "http://127.0.0.1:" + env["E2E_RELAY_PORT"],
		mailbox:    "http://127.0.0.1:" + env["MAILPIT_WEB_PORT"],
		hosts: map[string]string{
			hostOf(env["BACKEND_PUBLIC_BASE_URL"]): "127.0.0.1:" + env["OATHKEEPER_PROXY_PORT"],
			hostOf(env["KRATOS_PUBLIC_BASE_URL"]):  "127.0.0.1:" + env["KRATOS_PUBLIC_PORT"],
		},
		enforceFreshLogin: env["OAUTH2_ENFORCE_FRESH_LOGIN"] == "true",
		rememberLogin:     env["OAUTH2_REMEMBER_LOGIN_SESSION"] == "true",
		loginTransactions: env["OAUTH2_LOGIN_TRANSACTIONS"] == "true",
		linkedLogout:      env["OAUTH2_LINKED_LOGOUT"] == "true",
		firstPartyClients: strings.Split(env["OAUTH2_FIRST_PARTY_CLIENTS"], ","),
		enforceOrigin:     env["IDENTITY_INGRESS_ORIGIN_CHECK"] == "enforce",
	}, nil
}

func runStack(t *testing.T, arguments ...string) {
	t.Helper()
	if output, err := exec.Command("../../external/e2e/stack.sh", arguments...).CombinedOutput(); err != nil {
		t.Fatalf("stack.sh %v: %v: %s", arguments, err, output)
	}
}

// switchOff takes a service away, until switchOn or the end of the test.
func switchOff(t *testing.T, service string) {
	t.Helper()
	t.Cleanup(func() { switchOn(t, service) })
	runStack(t, service, "off")
}

func switchOn(t *testing.T, service string) {
	t.Helper()
	runStack(t, service, "on")
	if err := stack.waitUntilReady(time.Minute); err != nil {
		t.Fatal(err)
	}
}

// RoundTrip stands in for the TLS terminating proxy in front of Oathkeeper and Kratos. It
// refuses every other host, so nothing can reach a real server by accident, and an answer that
// did not come through the identity ingress.
func (s *identityStack) RoundTrip(req *http.Request) (*http.Response, error) {
	address, ok := s.hosts[req.URL.Host]
	if !ok {
		return nil, fmt.Errorf("%s is not part of the stack", req.URL.Host)
	}
	req = req.Clone(req.Context())
	req.Host = req.URL.Host
	req.URL = &url.URL{Scheme: "http", Host: address, Path: req.URL.Path, RawPath: req.URL.RawPath, RawQuery: req.URL.RawQuery}
	req.Header.Set("X-Forwarded-Proto", "https")
	resp, err := http.DefaultTransport.RoundTrip(req)
	// Via is on what it passes on, Server on its own refusals.
	if err == nil && resp.Header.Get("Via") != "1.1 Caddy" && resp.Header.Get("Server") != "Caddy" {
		resp.Body.Close()
		return nil, fmt.Errorf("%s answers without the identity ingress", address)
	}
	return resp, err
}

// waitUntilReady waits for Kratos, for the backend and Hydra behind Oathkeeper, and for
// Hydra's admin API.
func (s *identityStack) waitUntilReady(limit time.Duration) error {
	client := &http.Client{Transport: s, Timeout: 5 * time.Second}
	get := func(client *http.Client, address string) error {
		resp, err := client.Get(address)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(resp.Body)
			return fmt.Errorf("GET %s: %d %s", address, resp.StatusCode, body)
		}
		return nil
	}
	deadline := time.Now().Add(limit)
	for {
		err := get(client, s.auth+"/health/ready")
		if err == nil {
			err = get(client, s.api+"/api/health")
		}
		if err == nil {
			err = get(client, s.api+"/.well-known/openid-configuration")
		}
		if err == nil {
			err = get(direct, s.hydraAdmin+"/health/ready")
		}
		if err == nil || time.Now().After(deadline) {
			return err
		}
		time.Sleep(200 * time.Millisecond)
	}
}
