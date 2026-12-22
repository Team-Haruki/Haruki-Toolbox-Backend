//go:build ingress_live

// Live test of the identity ingress (external/identity-ingress): a real Caddy
// with the repository's Caddyfile between raw HTTP clients and stub upstreams
// in this process.
//
//	IDENTITY_INGRESS_IT_CADDY=/path/to/caddy \
//	  go test -tags ingress_live -count=1 -run TestIdentityIngress ./internal/architecture
//
// Without IDENTITY_INGRESS_IT_CADDY the test takes caddy from PATH. The version
// it is meant for is the one .github/workflows/identity-ingress.yml pins.
package architecture

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash"
	"io"
	"maps"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/fasthttp/websocket"
)

const (
	ingressOrigin      = "https://toolbox.example.com"
	ingressOtherOrigin = "https://toolbox-api.example.com:8443"
	ingressAppleTarget = "/self-service/methods/oidc/callback/apple"
	ingressTimeout     = 20 * time.Second
)

// ---- the ingress process ----

type ingressOptions struct {
	kratos     string // upstream address; empty: nothing listens there
	oathkeeper string
	backend    string
	mode       string // IDENTITY_INGRESS_ORIGIN_CHECK; empty: not set
	origins    string // IDENTITY_INGRESS_ALLOWED_ORIGINS; empty: the usual two
}

type ingressProcess struct {
	kratos     string // listener addresses
	oathkeeper string
	relay      string
	directory  string // the copy of external/identity-ingress it runs from
	env        []string
	output     *ingressOutput
}

// ingressOutput collects everything Caddy prints.
type ingressOutput struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (o *ingressOutput) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.Write(p)
}

func (o *ingressOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// entries returns the complete JSON log lines for which keep returns true.
func (o *ingressOutput) entries(keep func(map[string]any) bool) []map[string]any {
	var entries []map[string]any
	for line := range strings.Lines(o.String()) {
		var entry map[string]any
		if json.Unmarshal([]byte(line), &entry) == nil && keep(entry) {
			entries = append(entries, entry)
		}
	}
	return entries
}

func isOriginCheckEntry(entry map[string]any) bool { return entry["origin_check"] != nil }

func isRequestEntry(entry map[string]any) bool { return entry["msg"] == "handled request" }

// waitForOriginChecks returns the origin check lines once there are count of
// them. Caddy writes a line after it has answered.
func (o *ingressOutput) waitForOriginChecks(t *testing.T, count int) []map[string]any {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		entries := o.entries(isOriginCheckEntry)
		if len(entries) >= count || time.Now().After(deadline) {
			if len(entries) != count {
				t.Fatalf("log holds %d origin check lines, want %d", len(entries), count)
			}
			return entries
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func ingressCaddy(t *testing.T) string {
	t.Helper()
	name := os.Getenv("IDENTITY_INGRESS_IT_CADDY")
	if name == "" {
		name = "caddy"
	}
	path, err := exec.LookPath(name)
	if err != nil {
		t.Fatalf("no Caddy binary (%v); set IDENTITY_INGRESS_IT_CADDY", err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

var ingressPorts sync.Map // handed out in this run

// freeIngressPort returns a port for something that is started later. It lies
// below the range from which systems number connections and unspecified
// listeners, so nothing takes it in between.
func freeIngressPort(t *testing.T) string {
	t.Helper()
	for range 1000 {
		port := strconv.Itoa(20000 + rand.IntN(12000))
		if _, taken := ingressPorts.LoadOrStore(port, true); taken {
			continue
		}
		if listener, err := net.Listen("tcp", "127.0.0.1:"+port); err == nil {
			_ = listener.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return ""
}

// prepareIngress copies the configuration directory and builds the environment
// without starting anything.
func prepareIngress(t *testing.T, options ingressOptions) *ingressProcess {
	t.Helper()
	directory := t.TempDir()
	if err := os.CopyFS(directory, os.DirFS(filepath.Join(repositoryRoot(t), "external", "identity-ingress"))); err != nil {
		t.Fatal(err)
	}
	// reload.sh calls caddy by name, as in the container image.
	bin := t.TempDir()
	if err := os.Symlink(ingressCaddy(t), filepath.Join(bin, "caddy")); err != nil {
		t.Fatal(err)
	}
	for _, upstream := range []*string{&options.kratos, &options.oathkeeper, &options.backend} {
		if *upstream == "" {
			*upstream = "127.0.0.1:" + freeIngressPort(t)
		}
	}
	if options.origins == "" {
		options.origins = ingressOrigin + " " + ingressOtherOrigin
	}
	kratosPort, oathkeeperPort, relayPort := freeIngressPort(t), freeIngressPort(t), freeIngressPort(t)
	p := &ingressProcess{
		kratos:     "127.0.0.1:" + kratosPort,
		oathkeeper: "127.0.0.1:" + oathkeeperPort,
		relay:      "127.0.0.1:" + relayPort,
		directory:  directory,
		output:     &ingressOutput{},
	}
	p.env = []string{
		"PATH=" + bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"IDENTITY_INGRESS_BIND=127.0.0.1",
		"IDENTITY_INGRESS_ADMIN=127.0.0.1:" + freeIngressPort(t),
		"IDENTITY_INGRESS_KRATOS_PORT=" + kratosPort,
		"IDENTITY_INGRESS_OATHKEEPER_PORT=" + oathkeeperPort,
		"IDENTITY_INGRESS_RELAY_PORT=" + relayPort,
		"IDENTITY_INGRESS_KRATOS_UPSTREAM=" + options.kratos,
		"IDENTITY_INGRESS_OATHKEEPER_UPSTREAM=" + options.oathkeeper,
		"IDENTITY_INGRESS_BACKEND_UPSTREAM=" + options.backend,
		"IDENTITY_INGRESS_ALLOWED_ORIGINS=" + options.origins,
	}
	if options.mode != "" {
		p.env = append(p.env, "IDENTITY_INGRESS_ORIGIN_CHECK="+options.mode)
	}
	return p
}

// command runs a program from the ingress' own environment. Later values of a
// variable win, so extra overrides env.
func (p *ingressProcess) command(name string, args []string, extra ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Dir = p.directory
	cmd.Env = slices.Concat(p.env, extra)
	return cmd
}

func startIngress(t *testing.T, options ingressOptions) *ingressProcess {
	t.Helper()
	p := prepareIngress(t, options)
	p.start(t)
	return p
}

func (p *ingressProcess) start(t *testing.T, extraEnv ...string) {
	t.Helper()
	cmd := p.command(ingressCaddy(t), []string{"run", "--config", "Caddyfile", "--adapter", "caddyfile"}, extraEnv...)
	cmd.Stdout, cmd.Stderr = p.output, p.output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(ingressTimeout):
			t.Error("Caddy did not stop")
			_ = cmd.Process.Kill()
		}
		if t.Failed() {
			t.Logf("Caddy output:\n%s", p.output)
		}
	})
	deadline := time.Now().Add(ingressTimeout)
	for _, address := range []string{p.kratos, p.oathkeeper, p.relay} {
		for {
			conn, err := net.Dial("tcp", address)
			if err == nil {
				_ = conn.Close()
				break
			}
			select {
			case err := <-exited:
				exited <- err
				t.Fatalf("Caddy exited: %v", err)
			case <-time.After(20 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				t.Fatalf("Caddy does not listen on %s", address)
			}
		}
	}
}

// ---- stub upstream ----

// ingressRequest is what an upstream sees of a request.
type ingressRequest struct {
	Method, Target, Host string
	Header               http.Header
	Length               int64
	Encoding             []string
	Body                 string
}

type ingressUpstream struct {
	address string
	mu      sync.Mutex
	seen    []ingressRequest
}

func (u *ingressUpstream) take() []ingressRequest {
	u.mu.Lock()
	defer u.mu.Unlock()
	seen := u.seen
	u.seen = nil
	return seen
}

// startIngressUpstream records every request and answers with headers a proxy
// could be tempted to touch.
func startIngressUpstream(t *testing.T) *ingressUpstream {
	t.Helper()
	u := &ingressUpstream{}
	u.address = startIngressHandler(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("upstream: read body: %v", err)
		}
		u.mu.Lock()
		u.seen = append(u.seen, ingressRequest{
			Method: r.Method, Target: r.RequestURI, Host: r.Host, Header: r.Header.Clone(),
			Length: r.ContentLength, Encoding: r.TransferEncoding, Body: string(body),
		})
		u.mu.Unlock()
		w.Header().Set("Server", "stub")
		w.Header().Add("Set-Cookie", "ory_kratos_session=one; Path=/; HttpOnly")
		w.Header().Add("Set-Cookie", "csrf_token=two; Path=/; HttpOnly")
		w.Header().Set("Location", "https://toolbox.example.com/?code=three")
		w.Header().Set("Content-Encoding", "x-stub")
		w.WriteHeader(http.StatusSeeOther)
		_, _ = io.WriteString(w, "stub answer")
	})
	return u
}

func startIngressHandler(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server.Listener.Addr().String()
}

// ---- raw client ----

type ingressResponse struct {
	Status int
	Header http.Header
	Body   string
}

func rawIngressRequest(method, target, body string, headers ...string) string {
	lines := append([]string{method + " " + target + " HTTP/1.1", "Host: toolbox-auth.example.com"}, headers...)
	if body != "" {
		lines = append(lines, fmt.Sprintf("Content-Length: %d", len(body)))
	}
	return strings.Join(lines, "\r\n") + "\r\n\r\n" + body
}

func dialIngress(t *testing.T, address string) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := conn.SetDeadline(time.Now().Add(ingressTimeout)); err != nil {
		t.Fatal(err)
	}
	return conn
}

func readIngressResponse(t *testing.T, reader *bufio.Reader, method string) ingressResponse {
	t.Helper()
	for {
		response, err := http.ReadResponse(reader, &http.Request{Method: method})
		if err != nil {
			t.Fatalf("read response: %v", err)
		}
		if response.StatusCode == http.StatusContinue {
			continue
		}
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatalf("read response body: %v", err)
		}
		return ingressResponse{Status: response.StatusCode, Header: response.Header, Body: string(body)}
	}
}

// sendIngress sends one request exactly as written.
func sendIngress(t *testing.T, address, raw string) ingressResponse {
	t.Helper()
	conn := dialIngress(t, address)
	if _, err := io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}
	method, _, _ := strings.Cut(raw, " ")
	return readIngressResponse(t, bufio.NewReader(conn), method)
}

// ---- tests ----

// Whatever the upstreams see today when a client or the edge proxy connects to
// them, they must see through the ingress, on both listeners.
func TestIdentityIngressPassesEverythingThrough(t *testing.T) {
	t.Parallel()
	upstream := startIngressUpstream(t)
	p := startIngress(t, ingressOptions{kratos: upstream.address, oathkeeper: upstream.address, mode: "enforce"})

	edge := []string{
		"X-Forwarded-For: 203.0.113.7", "X-Forwarded-Proto: https", "X-Forwarded-Host: toolbox-auth.example.com",
		"X-Real-IP: 203.0.113.7", "User-Agent: Mozilla/5.0", "Accept-Encoding: gzip, br",
	}
	cases := []struct{ name, raw string }{
		{"edge headers", rawIngressRequest("GET", "/self-service/login/browser?return_to=%2F", "", edge...)},
		{"no headers at all", rawIngressRequest("GET", "/", "")},
		{"client address chain", rawIngressRequest("GET", "/", "", "X-Forwarded-For: 198.51.100.1, 203.0.113.7")},
		{"only the scheme forwarded", rawIngressRequest("GET", "/", "", "X-Forwarded-Proto: https")},
		{"only the host forwarded", rawIngressRequest("GET", "/", "", "X-Forwarded-Host: elsewhere.example.com")},
		{"other proxy headers", rawIngressRequest("GET", "/", "",
			"Forwarded: for=203.0.113.7;proto=https", "Via: 1.1 edge", "True-Client-IP: 203.0.113.7",
			"CF-Connecting-IP: 203.0.113.7", "X-Forwarded-Port: 443", "X-Forwarded-Uri: /elsewhere")},
		{"identity headers from a client", rawIngressRequest("GET", "/api/user/me", "",
			"X-User-Id: 1", "X-Kratos-Identity-Id: spoofed", "X-Auth-Proxy-Secret: guess")},
		{"credentials and repeated headers", rawIngressRequest("GET", "/", "",
			"Cookie: a=1; b=2", "Cookie: c=3", "Authorization: Bearer token", "X-Upload-Code: code", "Accept: a", "Accept: b")},
		{"placeholders are text", rawIngressRequest("GET", "/?q={env.HOME}", "",
			"X-Forwarded-For: {env.HOME}", "X-Forwarded-Host: {http.request.uri}", "X-Test: {env.HOME}")},
		{"unusual path and query", rawIngressRequest("GET", "/a%2Fb//c/../d/%E6%98%9F/;x=1?a=1;b=2&c=%zz&d&d=", "")},
		{"certificate challenge path", rawIngressRequest("GET", "/.well-known/acme-challenge/token", "")},
		{"40 KiB of cookies", rawIngressRequest("GET", "/", "", "Cookie: a="+strings.Repeat("x", 40<<10))},
		{"form post", rawIngressRequest("POST", "/self-service/login?flow=1", "identifier=a&password=b",
			append(edge, "Origin: "+ingressOrigin, "Content-Type: application/x-www-form-urlencoded")...)},
		{"expect continue", rawIngressRequest("PUT", "/", "body", "Origin: "+ingressOrigin, "Expect: 100-continue")},
		{"empty post", rawIngressRequest("POST", "/", "", "Origin: "+ingressOrigin, "Content-Length: 0")},
		{"chunked post", rawIngressRequest("POST", "/", "", "Origin: "+ingressOrigin, "Transfer-Encoding: chunked") + "4\r\nbody\r\n0\r\n\r\n"},
		{"preflight", rawIngressRequest("OPTIONS", "/self-service/login", "",
			"Origin: https://elsewhere.example.com", "Access-Control-Request-Method: POST")},
		{"head", rawIngressRequest("HEAD", "/", "")},
		// What nginx speaks to its upstreams by default.
		{"HTTP/1.0", "GET /old HTTP/1.0\r\nHost: toolbox-auth.example.com\r\nX-Forwarded-For: 203.0.113.7\r\n\r\n"},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			wantResponse := sendIngress(t, upstream.address, test.raw)
			want := upstream.take()
			if len(want) != 1 {
				t.Fatalf("the stub saw %d direct requests", len(want))
			}
			for listener, address := range map[string]string{"kratos": p.kratos, "oathkeeper": p.oathkeeper} {
				response := sendIngress(t, address, test.raw)
				if got := upstream.take(); !reflect.DeepEqual(got, want) {
					t.Errorf("%s listener: the upstream saw\n%+v\nand without the ingress\n%+v", listener, got, want)
				}
				for _, r := range []ingressResponse{response, wantResponse} {
					r.Header.Del("Date")
				}
				// The one trace the ingress leaves, and only towards the client.
				if via := response.Header.Values("Via"); !slices.Equal(via, []string{"1.1 Caddy"}) {
					t.Errorf("%s listener: Via = %q", listener, via)
				}
				response.Header.Del("Via")
				if !reflect.DeepEqual(response, wantResponse) {
					t.Errorf("%s listener: the client saw\n%+v\nand without the ingress\n%+v", listener, response, wantResponse)
				}
			}
		})
	}

	// The ways in which the upstream can see something else.
	t.Run("repeated forwarded headers are joined", func(t *testing.T) {
		sendIngress(t, p.oathkeeper, rawIngressRequest("GET", "/", "", "X-Forwarded-For: 198.51.100.1", "X-Forwarded-For: 203.0.113.7"))
		got := upstream.take()[0].Header.Values("X-Forwarded-For")
		if !slices.Equal(got, []string{"198.51.100.1,203.0.113.7"}) {
			t.Errorf("X-Forwarded-For = %q", got)
		}
	})
	t.Run("names with an underscore or a dot are dropped", func(t *testing.T) {
		sendIngress(t, p.oathkeeper, rawIngressRequest("GET", "/", "", "X_Forwarded_For: 198.51.100.1", "X.Forwarded.For: 198.51.100.1", "X-Test: 1"))
		if got := upstream.take()[0].Header; !reflect.DeepEqual(got, http.Header{"X-Test": {"1"}}) {
			t.Errorf("the upstream saw %v", got)
		}
	})
	t.Run("a client cannot strip forwarded headers", func(t *testing.T) {
		sendIngress(t, p.oathkeeper, rawIngressRequest("GET", "/", "",
			"X-Forwarded-For: 203.0.113.7", "X-Forwarded-Proto: https", "Connection: X-Forwarded-For, X-Forwarded-Proto"))
		header := upstream.take()[0].Header
		if header.Get("X-Forwarded-For") != "203.0.113.7" || header.Get("X-Forwarded-Proto") != "https" {
			t.Errorf("the upstream saw %v", header)
		}
	})
}

// The identity services reach the backend's internal port through the relay,
// and through nothing else; the relay leads to nothing else.
func TestIdentityIngressRelay(t *testing.T) {
	t.Parallel()
	backend, public := startIngressUpstream(t), startIngressUpstream(t)
	p := startIngress(t, ingressOptions{kratos: public.address, oathkeeper: public.address, backend: backend.address})

	call := rawIngressRequest("POST", "/internal/identity/test?flow=1", `{"a":1}`, "Authorization: Bearer token", "Content-Type: application/json")
	sendIngress(t, backend.address, call)
	want := backend.take()
	if response := sendIngress(t, p.relay, call); response.Status != http.StatusSeeOther || response.Body != "stub answer" {
		t.Errorf("the identity service saw %+v", response)
	}
	if got := backend.take(); !reflect.DeepEqual(got, want) {
		t.Errorf("the backend saw\n%+v\nand without the ingress\n%+v", got, want)
	}

	for _, target := range []string{
		"/", "/health/", "/api/user/me", "/internal/", "/internal/identity", "/internal/identityx/test", "/internal/other",
		"/internal/identity/../other", "/internal/identity/%2e%2e/other", "/internal/identity/..%2fother", "/internal/identity/a/../../other",
	} {
		if response := sendIngress(t, p.relay, rawIngressRequest("GET", target, "")); response.Status != http.StatusNotFound {
			t.Errorf("relay: %s: status %d", target, response.Status)
		}
	}
	for _, address := range []string{p.kratos, p.oathkeeper} {
		sendIngress(t, address, call)
	}
	if got := backend.take(); len(got) != 0 {
		t.Errorf("the backend saw %+v", got)
	}
	if got := public.take(); len(got) != 2 {
		t.Errorf("the services with a public port saw %+v", got)
	}

	// As long as the backend has no internal port.
	const secret = "S3CRET"
	off := startIngress(t, ingressOptions{})
	if response := sendIngress(t, off.relay, rawIngressRequest("POST", "/internal/identity/"+secret+"?a="+secret, secret, "Authorization: Bearer "+secret)); response.Status != http.StatusBadGateway {
		t.Errorf("status %d without an internal port", response.Status)
	}
	if strings.Contains(off.output.String(), secret) {
		t.Error("the log contains the secret")
	}
}

// The health check of docker-compose.yml, except that the port differs here.
func TestIdentityIngressHealthCheck(t *testing.T) {
	t.Parallel()
	check := loadComposeServices(t, filepath.Join(repositoryRoot(t), "docker-compose.yml"))["identity-ingress"].Healthcheck.Test
	if len(check) == 0 {
		t.Fatal("the service has no health check")
	}
	path, ok := strings.CutPrefix(check[len(check)-1], "http://127.0.0.1:4480")
	if !ok {
		t.Fatalf("the health check %q does not ask the relay listener", check)
	}
	p := startIngress(t, ingressOptions{mode: "enforce"}) // healthy without any upstream
	if response := sendIngress(t, p.relay, rawIngressRequest("GET", path, "")); response.Status != http.StatusOK {
		t.Errorf("status %d", response.Status)
	}
	// A refusal is always logged. Once its line is there, one of the health
	// check would be there too.
	sendIngress(t, p.kratos, rawIngressRequest("POST", "/", "", "Content-Length: 0"))
	p.output.waitForOriginChecks(t, 1)
	if entries := p.output.entries(isRequestEntry); len(entries) != 1 {
		t.Errorf("every health check is logged: %v", entries)
	}
}

// ingressOriginCases drives both modes: what enforce refuses, log passes and
// reports.
var ingressOriginCases = []struct {
	name, method, target string
	headers              []string
	refused              bool
	path, origin         string // as logged
}{
	{name: "allowed origin", method: "POST", target: "/self-service/login?flow=f", headers: []string{"Origin: " + ingressOrigin}},
	{name: "second allowed origin", method: "POST", target: "/self-service/login?flow=f", headers: []string{"Origin: " + ingressOtherOrigin}},
	{name: "lower-case header name", method: "DELETE", target: "/sessions", headers: []string{"origin: " + ingressOrigin}},
	{name: "GET without origin", method: "GET", target: "/sessions/whoami"},
	{name: "GET from elsewhere", method: "GET", target: "/self-service/login/browser", headers: []string{"Origin: https://evil.example"}},
	{name: "HEAD without origin", method: "HEAD", target: "/"},
	{name: "preflight from elsewhere", method: "OPTIONS", target: "/self-service/login", headers: []string{"Origin: https://evil.example"}},

	{name: "GET with a code", method: "GET", target: "/self-service/recovery?flow=f&code=1"},
	{name: "GET with a form token inside another value", method: "GET", target: "/self-service/login/browser?return_to=%2F%3Fa%26csrf_token%3Dt"},
	{name: "GET with a form token, allowed origin", method: "GET", target: "/self-service/login?flow=f&csrf_token=t", headers: []string{"Origin: " + ingressOrigin}},
	{name: "GET with a form token", method: "GET", target: "/self-service/login?flow=f&csrf_token=t", refused: true, path: "/self-service/login", origin: "missing"},
	{name: "GET with a form token from elsewhere", method: "GET", target: "/self-service/login?csrf_token=t", headers: []string{"Origin: https://evil.example"}, refused: true, path: "/self-service/login", origin: "https://evil.example"},
	{name: "GET with an encoded form token", method: "GET", target: "/self-service/login?flow=f&csrf%5Ftoken=t", refused: true, path: "/self-service/login", origin: "missing"},
	{name: "GET with a repeated form token", method: "GET", target: "/self-service/login?csrf_token=&csrf_token=t", refused: true, path: "/self-service/login", origin: "missing"},
	{name: "GET with a form token in a malformed query", method: "GET", target: "/self-service/login?a=%zz&b;c&csrf_token=t", refused: true, path: "/self-service/login", origin: "missing"},

	{name: "POST without origin", method: "POST", target: "/self-service/login?flow=f", refused: true, path: "/self-service/login", origin: "missing"},
	{name: "PUT without origin", method: "PUT", target: "/self-service/login", refused: true, path: "/self-service/login", origin: "missing"},
	{name: "PATCH without origin", method: "PATCH", target: "/self-service/login", refused: true, path: "/self-service/login", origin: "missing"},
	{name: "DELETE without origin", method: "DELETE", target: "/sessions/0b1f0d3e-0000-4000-8000-000000000000", refused: true, path: "/sessions/{id}", origin: "missing"},
	{name: "unknown method without origin", method: "patch", target: "/self-service/login", refused: true, path: "/self-service/login", origin: "missing"},
	{name: "empty origin", method: "POST", target: "/", headers: []string{"Origin:"}, refused: true, path: "other", origin: "missing"},
	{name: "opaque origin", method: "POST", target: "/", headers: []string{"Origin: null"}, refused: true, path: "other", origin: "null"},
	{name: "other origin", method: "POST", target: "/", headers: []string{"Origin: https://evil.example"}, refused: true, path: "other", origin: "https://evil.example"},
	{name: "sibling host", method: "POST", target: "/", headers: []string{"Origin: https://other.example.com"}, refused: true, path: "other", origin: "https://other.example.com"},
	{name: "allowed origin as prefix", method: "POST", target: "/", headers: []string{"Origin: " + ingressOrigin + ".evil.example"}, refused: true, path: "other", origin: ingressOrigin + ".evil.example"},
	{name: "allowed origin as subdomain suffix", method: "POST", target: "/", headers: []string{"Origin: https://evil.toolbox.example.com"}, refused: true, path: "other", origin: "https://evil.toolbox.example.com"},
	{name: "allowed origin as user name", method: "POST", target: "/", headers: []string{"Origin: " + ingressOrigin + "@evil.example"}, refused: true, path: "other", origin: "malformed"},
	{name: "other scheme", method: "POST", target: "/", headers: []string{"Origin: http://toolbox.example.com"}, refused: true, path: "other", origin: "http://toolbox.example.com"},
	{name: "other port", method: "POST", target: "/", headers: []string{"Origin: https://toolbox-api.example.com"}, refused: true, path: "other", origin: "https://toolbox-api.example.com"},
	{name: "default port spelled out", method: "POST", target: "/", headers: []string{"Origin: " + ingressOrigin + ":443"}, refused: true, path: "other", origin: ingressOrigin + ":443"},
	{name: "trailing slash", method: "POST", target: "/", headers: []string{"Origin: " + ingressOrigin + "/"}, refused: true, path: "other", origin: "malformed"},
	{name: "upper-case host", method: "POST", target: "/", headers: []string{"Origin: https://TOOLBOX.example.com"}, refused: true, path: "other", origin: "https://TOOLBOX.example.com"},
	{name: "placeholder", method: "POST", target: "/", headers: []string{"Origin: {env.IDENTITY_INGRESS_ALLOWED_ORIGINS}"}, refused: true, path: "other", origin: "malformed"},

	{name: "repeated origin, allowed first", method: "POST", target: "/", headers: []string{"Origin: " + ingressOrigin, "Origin: https://evil.example"}, refused: true, path: "other", origin: "malformed"},
	{name: "repeated origin, allowed last", method: "POST", target: "/", headers: []string{"Origin: https://evil.example", "Origin: " + ingressOrigin}, refused: true, path: "other", origin: "malformed"},
	{name: "repeated origin, both allowed", method: "POST", target: "/", headers: []string{"Origin: " + ingressOrigin, "Origin: " + ingressOrigin}, refused: true, path: "other", origin: "malformed"},
	{name: "repeated origin, one empty", method: "POST", target: "/", headers: []string{"Origin: " + ingressOrigin, "Origin:"}, refused: true, path: "other", origin: "malformed"},
	{name: "list of origins", method: "POST", target: "/", headers: []string{"Origin: " + ingressOrigin + " " + ingressOtherOrigin}, refused: true, path: "other", origin: "malformed"},

	{name: "headers that are not Origin", method: "POST", target: "/self-service/login", headers: []string{
		"Referer: " + ingressOrigin + "/user/login", "X-Origin: " + ingressOrigin, "X-Forwarded-Origin: " + ingressOrigin,
		"X-Forwarded-Host: toolbox.example.com", "X-Forwarded-Proto: https", "X-Forwarded-For: 127.0.0.1",
		"Sec-Fetch-Site: same-origin", "X-HTTP-Method-Override: GET", "X-Forwarded-Method: GET", "X-Original-Method: GET",
		"X-Original-URL: " + ingressAppleTarget, "X-Forwarded-Uri: " + ingressAppleTarget,
	}, refused: true, path: "/self-service/login", origin: "missing"},
	{name: "origin declared hop-by-hop", method: "POST", target: "/", headers: []string{"Origin: https://evil.example", "Connection: Origin"}, refused: true, path: "other", origin: "https://evil.example"},

	{name: "Apple callback without origin", method: "POST", target: ingressAppleTarget},
	{name: "Apple callback from Apple", method: "POST", target: ingressAppleTarget, headers: []string{"Origin: https://appleid.apple.com"}},
	{name: "Apple callback with a query", method: "POST", target: ingressAppleTarget + "?state=s"},
	{name: "Apple callback, PUT", method: "PUT", target: ingressAppleTarget, refused: true, path: ingressAppleTarget, origin: "missing"},
	{name: "Apple callback, DELETE", method: "DELETE", target: ingressAppleTarget, refused: true, path: ingressAppleTarget, origin: "missing"},
	{name: "Apple callback, lower-case method", method: "post", target: ingressAppleTarget, refused: true, path: ingressAppleTarget, origin: "missing"},
	{name: "Google callback", method: "POST", target: "/self-service/methods/oidc/callback/google", refused: true, path: "/self-service/methods/oidc/callback/google", origin: "missing"},
	{name: "Apple callback, trailing slash", method: "POST", target: ingressAppleTarget + "/", refused: true, path: "other", origin: "missing"},
	{name: "Apple callback, longer name", method: "POST", target: ingressAppleTarget + "s", refused: true, path: ingressAppleTarget + "s", origin: "missing"},
	{name: "Apple callback, below it", method: "POST", target: ingressAppleTarget + "/self-service/login", refused: true, path: ingressAppleTarget + "/self-service/login", origin: "missing"},
	{name: "Apple callback, dot segments out", method: "POST", target: ingressAppleTarget + "/../../../../login", refused: true, path: "other", origin: "missing"},
	{name: "Apple callback, encoded dot segments out", method: "POST", target: ingressAppleTarget + "%2f..%2fgoogle", refused: true, path: "other", origin: "missing"},
	{name: "Apple callback, dot segments in", method: "POST", target: "/self-service/login/.." + strings.TrimPrefix(ingressAppleTarget, "/self-service"), refused: true, path: "other", origin: "missing"},
	{name: "Apple callback, doubled slash", method: "POST", target: "/" + ingressAppleTarget, refused: true, path: "other", origin: "missing"},
	{name: "Apple callback, upper case", method: "POST", target: "/SELF-SERVICE/methods/oidc/callback/APPLE", refused: true, path: "other", origin: "missing"},
	{name: "Apple callback, encoded letter", method: "POST", target: "/self-service/methods/oidc/callback/%61pple", refused: true, path: ingressAppleTarget, origin: "missing"},
	{name: "Apple callback, encoded slash", method: "POST", target: "/self-service/methods/oidc/callback%2Fapple", refused: true, path: ingressAppleTarget, origin: "missing"},
	{name: "Apple callback, path parameter", method: "POST", target: ingressAppleTarget + ";a=b", refused: true, path: "other", origin: "missing"},
	{name: "Apple callback, fragment", method: "POST", target: ingressAppleTarget + "#a", refused: true, path: "other", origin: "missing"},
	{name: "Apple callback, encoded question mark", method: "POST", target: ingressAppleTarget + "%3Fa", refused: true, path: "other", origin: "missing"},
	{name: "Apple callback, encoded NUL", method: "POST", target: ingressAppleTarget + "%00", refused: true, path: "other", origin: "missing"},
	{name: "Apple callback, encoded line break", method: "POST", target: ingressAppleTarget + "%0A", refused: true, path: "other", origin: "missing"},
	{name: "Apple callback in the query", method: "POST", target: "/self-service/login?x=" + ingressAppleTarget, refused: true, path: "/self-service/login", origin: "missing"},
	{name: "Apple callback, absolute form", method: "POST", target: "http://toolbox-auth.example.com" + ingressAppleTarget, refused: true, path: ingressAppleTarget, origin: "missing"},
}

func TestIdentityIngressOriginCheck(t *testing.T) {
	t.Parallel()
	for _, mode := range []struct{ value, verdict string }{
		{"enforce", "refused"},
		{"log", "would_refuse"},
		{"", "would_refuse"}, // the default
	} {
		t.Run("mode="+mode.value, func(t *testing.T) {
			t.Parallel()
			upstream := startIngressUpstream(t)
			p := startIngress(t, ingressOptions{kratos: upstream.address, oathkeeper: upstream.address, mode: mode.value})
			logged := 0
			for _, test := range ingressOriginCases {
				ok := t.Run(test.name, func(t *testing.T) {
					raw := rawIngressRequest(test.method, test.target, "", append(test.headers, "User-Agent: test-agent", "Content-Length: 0")...)
					response := sendIngress(t, p.kratos, raw)
					reached := upstream.take()

					if test.refused && mode.value == "enforce" {
						if response.Status != http.StatusForbidden || len(reached) != 0 {
							t.Errorf("status %d, %d requests reached the upstream; want a refusal", response.Status, len(reached))
						}
						var body struct {
							Error struct {
								Code    int    `json:"code"`
								Message string `json:"message"`
							} `json:"error"`
						}
						if err := json.Unmarshal([]byte(response.Body), &body); err != nil || body.Error.Code != http.StatusForbidden || body.Error.Message == "" {
							t.Errorf("body %q (%v)", response.Body, err)
						}
						if got := response.Header.Get("Content-Type"); got != "application/json" {
							t.Errorf("Content-Type = %q", got)
						}
					} else {
						if response.Status != http.StatusSeeOther || len(reached) != 1 {
							t.Fatalf("status %d, %d requests reached the upstream; want it passed on", response.Status, len(reached))
						}
						var origins []string
						for _, header := range test.headers {
							if name, value, _ := strings.Cut(header, ":"); strings.EqualFold(name, "Origin") {
								origins = append(origins, strings.TrimSpace(value))
							}
						}
						if slices.Contains(test.headers, "Connection: Origin") {
							origins = nil // hop-by-hop, so not for the upstream
						}
						if reached[0].Method != test.method || !slices.Equal(reached[0].Header.Values("Origin"), origins) {
							t.Errorf("the upstream saw %+v", reached[0])
						}
					}

					if !test.refused {
						return
					}
					logged++
					entry := p.output.waitForOriginChecks(t, logged)[logged-1]
					for _, field := range []string{"ts", "duration", "size"} {
						delete(entry, field)
					}
					want := map[string]any{
						"level": "info", "logger": "http.log.access", "msg": "handled request",
						"status": float64(response.Status), "origin_check": mode.verdict,
						"method": test.method, "path": test.path, "origin": test.origin, "user_agent": "test-agent",
					}
					if !maps.Equal(entry, want) {
						t.Errorf("logged %v, want %v", entry, want)
					}
				})
				if !ok {
					t.FailNow() // the log lines no longer line up
				}
			}

			// Requests that pass the check are not logged, on either listener,
			// and the other listener has no check.
			for _, method := range []string{"POST", "PUT", "PATCH", "DELETE"} {
				if response := sendIngress(t, p.oathkeeper, rawIngressRequest(method, "/api/oauth2/token", "", "Content-Length: 0")); response.Status != http.StatusSeeOther {
					t.Errorf("%s without origin on the Oathkeeper listener: status %d", method, response.Status)
				}
			}
			sendIngress(t, p.kratos, rawIngressRequest("POST", "/", "", "Content-Length: 0"))
			p.output.waitForOriginChecks(t, logged+1)
			if entries := p.output.entries(isRequestEntry); len(entries) != logged+1 {
				t.Errorf("%d requests logged, want %d", len(entries), logged+1)
			}
		})
	}
}

// Entries that no origin can equal must not let requests through that carry
// something else.
func TestIdentityIngressMistakesInTheAllowList(t *testing.T) {
	t.Parallel()
	upstream := startIngressUpstream(t)
	p := startIngress(t, ingressOptions{
		kratos: upstream.address, mode: "enforce",
		origins: `null "" * ` + ingressOrigin + "," + ingressOtherOrigin,
	})
	for _, headers := range [][]string{
		nil,
		{"Origin:"},
		{"Origin: null"},
		{"Origin: *"},
		{"Origin: " + ingressOrigin},
		{"Origin: " + ingressOrigin, "Origin: " + ingressOtherOrigin},
	} {
		if response := sendIngress(t, p.kratos, rawIngressRequest("POST", "/", "", append(headers, "Content-Length: 0")...)); response.Status != http.StatusForbidden {
			t.Errorf("status %d with %q", response.Status, headers)
		}
	}
}

// The verdict belongs to a request, not to its connection.
func TestIdentityIngressChecksEveryRequestOfAConnection(t *testing.T) {
	t.Parallel()
	upstream := startIngressUpstream(t)
	p := startIngress(t, ingressOptions{kratos: upstream.address, mode: "enforce"})
	conn := dialIngress(t, p.kratos)
	reader := bufio.NewReader(conn)
	for _, step := range []struct {
		raw    string
		status int
	}{
		{rawIngressRequest("POST", ingressAppleTarget, "a=b"), http.StatusSeeOther},
		{rawIngressRequest("POST", "/self-service/login", "a=b"), http.StatusForbidden},
		{rawIngressRequest("POST", "/self-service/login", "a=b", "Origin: "+ingressOrigin), http.StatusSeeOther},
		{rawIngressRequest("POST", "/self-service/login", "a=b"), http.StatusForbidden},
	} {
		if _, err := io.WriteString(conn, step.raw); err != nil {
			t.Fatal(err)
		}
		if got := readIngressResponse(t, reader, "POST"); got.Status != step.status {
			t.Errorf("status %d, want %d for\n%s", got.Status, step.status, step.raw)
		}
	}
}

// startIngressEarlyAnswerer answers each request before it has read the body and
// keeps the connection open. It counts connections and objects to a second
// request on one.
func startIngressEarlyAnswerer(t *testing.T, answer string) (string, *atomic.Int32) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	connections := &atomic.Int32{}
	var running sync.WaitGroup
	serve := func(conn net.Conn) {
		defer func() { _ = conn.Close() }()
		_ = conn.SetDeadline(time.Now().Add(ingressTimeout))
		reader := bufio.NewReader(conn)
		request, err := http.ReadRequest(reader)
		if err != nil {
			t.Errorf("upstream: %v", err)
			return
		}
		if request.Close {
			t.Error("the upstream is asked to close the connection")
		}
		_, _ = fmt.Fprintf(conn, "HTTP/1.1 401 Unauthorized\r\nContent-Length: %d\r\n\r\n%s", len(answer), answer)
		_, _ = io.Copy(io.Discard, request.Body)
		if _, err := http.ReadRequest(reader); err == nil {
			t.Error("a second request on the same upstream connection")
		}
	}
	running.Go(func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			connections.Add(1)
			running.Go(func() { serve(conn) })
		}
	})
	t.Cleanup(func() {
		_ = listener.Close()
		running.Wait()
	})
	return listener.Addr().String(), connections
}

// A connection to an upstream carries one request, so that no client can get
// what belongs to another one.
func TestIdentityIngressDoesNotShareUpstreamConnections(t *testing.T) {
	t.Parallel()
	const answer = "sign in first"
	upstream, connections := startIngressEarlyAnswerer(t, answer)
	p := startIngress(t, ingressOptions{kratos: upstream, oathkeeper: upstream, mode: "enforce"})
	requests := int32(0)
	for _, address := range []string{p.kratos, p.oathkeeper} {
		for _, raw := range []string{
			rawIngressRequest("GET", "/", ""),
			rawIngressRequest("POST", "/", strings.Repeat("x", 1<<10), "Origin: "+ingressOrigin),
			rawIngressRequest("POST", "/", strings.Repeat("x", 1<<20), "Origin: "+ingressOrigin),
			rawIngressRequest("GET", "/", ""),
		} {
			requests++
			conn := dialIngress(t, address)
			go func() { _, _ = io.WriteString(conn, raw) }() // the answer may come first
			method, _, _ := strings.Cut(raw, " ")
			if got := readIngressResponse(t, bufio.NewReader(conn), method); got.Status != http.StatusUnauthorized || got.Body != answer {
				t.Errorf("request %d: status %d, body %q", requests, got.Status, got.Body)
			}
		}
	}
	if got := connections.Load(); got != requests {
		t.Errorf("%d upstream connections for %d requests", got, requests)
	}
}

func startIngressEcho(t *testing.T) string {
	t.Helper()
	upgrader := websocket.Upgrader{Subprotocols: []string{"test"}, CheckOrigin: func(*http.Request) bool { return true }}
	return startIngressHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Forwarded-For") != "203.0.113.7" || r.Header.Get("Cookie") != "ory_kratos_session=s" || r.RequestURI != "/api/inherit/jobs/1/ws?ticket=t" {
			t.Errorf("the upstream saw %s with %v", r.RequestURI, r.Header)
		}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		defer func() { _ = conn.Close() }()
		// The server speaks first, as the job progress stream does.
		if err := conn.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
			return
		}
		for {
			kind, message, err := conn.ReadMessage()
			if err != nil || conn.WriteMessage(kind, message) != nil {
				return
			}
		}
	})
}

func dialIngressWebSocket(t *testing.T, address string) *websocket.Conn {
	t.Helper()
	dialer := websocket.Dialer{HandshakeTimeout: ingressTimeout, Subprotocols: []string{"test"}}
	conn, response, err := dialer.Dial("ws://"+address+"/api/inherit/jobs/1/ws?ticket=t", http.Header{
		"Origin": {ingressOrigin}, "Cookie": {"ory_kratos_session=s"}, "X-Forwarded-For": {"203.0.113.7"},
	})
	if err != nil {
		t.Fatalf("WebSocket: %v (%v)", err, response)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if conn.Subprotocol() != "test" {
		t.Errorf("subprotocol %q", conn.Subprotocol())
	}
	if _, message, err := conn.ReadMessage(); err != nil || string(message) != "hello" {
		t.Fatalf("first message %q (%v)", message, err)
	}
	return conn
}

func echoIngressWebSocket(t *testing.T, conn *websocket.Conn, kind int, message []byte) {
	t.Helper()
	if err := conn.WriteMessage(kind, message); err != nil {
		t.Fatalf("WebSocket write: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(ingressTimeout))
	gotKind, got, err := conn.ReadMessage()
	if err != nil || gotKind != kind || !bytes.Equal(got, message) {
		t.Fatalf("WebSocket echo: %d bytes of kind %d (%v)", len(got), gotKind, err)
	}
}

func TestIdentityIngressWebSocket(t *testing.T) {
	t.Parallel()
	echo := startIngressEcho(t)
	p := startIngress(t, ingressOptions{kratos: echo, oathkeeper: echo, mode: "enforce"})
	for _, address := range []string{p.oathkeeper, p.kratos} {
		conn := dialIngressWebSocket(t, address)
		echoIngressWebSocket(t, conn, websocket.TextMessage, []byte("text"))
		echoIngressWebSocket(t, conn, websocket.BinaryMessage, bytes.Repeat([]byte{0, 1, 2, 3}, 256<<10))
	}
}

// ingressUploadStub hashes the request body and reports when the first bytes
// are there.
type ingressUploadStub struct {
	address string
	started chan struct{}
	length  chan int64
}

func startIngressUploadStub(t *testing.T) *ingressUploadStub {
	t.Helper()
	s := &ingressUploadStub{started: make(chan struct{}, 1), length: make(chan int64, 1)}
	s.address = startIngressHandler(t, func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength == 0 {
			return // not an upload
		}
		s.length <- r.ContentLength
		first := make([]byte, 1)
		if _, err := io.ReadFull(r.Body, first); err != nil {
			t.Errorf("upstream: %v", err)
			return
		}
		s.started <- struct{}{}
		digest := sha256.New()
		digest.Write(first)
		if _, err := io.Copy(digest, r.Body); err != nil {
			t.Errorf("upstream: %v", err)
		}
		_, _ = io.WriteString(w, hex.EncodeToString(digest.Sum(nil)))
	})
	return s
}

// upload sends size bytes, the first 64 KiB before the upstream has confirmed
// anything and the rest after between has returned.
func (s *ingressUploadStub) upload(t *testing.T, address string, size int64, chunked bool, between func()) {
	t.Helper()
	conn := dialIngress(t, address)
	_ = conn.SetDeadline(time.Now().Add(2 * time.Minute))
	framing := fmt.Sprintf("Content-Length: %d", size)
	if chunked {
		framing = "Transfer-Encoding: chunked"
	}
	if _, err := io.WriteString(conn, rawIngressRequest("POST", "/api/manual/jp/suite", "", "Origin: "+ingressOrigin, framing)); err != nil {
		t.Fatal(err)
	}
	digest := sha256.New()
	block := make([]byte, 64<<10)
	for i := range block {
		block[i] = byte(i * 7)
	}
	writeBlock := func(digest hash.Hash, n int64) {
		data := block[:min(n, int64(len(block)))]
		digest.Write(data)
		if chunked {
			data = slices.Concat(fmt.Appendf(nil, "%x\r\n", len(data)), data, []byte("\r\n"))
		}
		if _, err := conn.Write(data); err != nil {
			t.Fatalf("upload: %v", err)
		}
	}
	writeBlock(digest, size)
	select {
	case <-s.started:
	case <-time.After(ingressTimeout):
		t.Fatal("the upstream gets nothing until the upload is complete")
	}
	if between != nil {
		between()
	}
	for left := size - int64(len(block)); left > 0; left -= int64(len(block)) {
		writeBlock(digest, left)
	}
	want := size
	if chunked {
		want = -1
		if _, err := io.WriteString(conn, "0\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
	}
	response := readIngressResponse(t, bufio.NewReader(conn), "POST")
	if response.Status != http.StatusOK || response.Body != hex.EncodeToString(digest.Sum(nil)) {
		t.Errorf("status %d, digest %q", response.Status, response.Body)
	}
	if got := <-s.length; got != want {
		t.Errorf("the upstream saw Content-Length %d, want %d", got, want)
	}
}

// Larger than any body the backend accepts, and never held back.
func TestIdentityIngressLargeUpload(t *testing.T) {
	t.Parallel()
	stub := startIngressUploadStub(t)
	p := startIngress(t, ingressOptions{kratos: stub.address, oathkeeper: stub.address, mode: "enforce"})
	stub.upload(t, p.oathkeeper, 160<<20+123, false, nil)
	stub.upload(t, p.oathkeeper, 32<<20+123, true, nil)
	stub.upload(t, p.kratos, 1<<20, false, nil)
}

// A response reaches the client as it is written, not once it is complete.
func TestIdentityIngressStreamsResponses(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	upstream := startIngressHandler(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: 1\n")
		_ = http.NewResponseController(w).Flush()
		select {
		case <-release:
		case <-time.After(ingressTimeout):
			t.Error("the client did not get the first part")
		}
		_, _ = io.WriteString(w, "data: 2\n")
	})
	p := startIngress(t, ingressOptions{oathkeeper: upstream})
	response, err := http.Get("http://" + p.oathkeeper + "/")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	reader := bufio.NewReader(response.Body)
	if line, err := reader.ReadString('\n'); err != nil || line != "data: 1\n" {
		t.Fatalf("first part %q (%v)", line, err)
	}
	close(release)
	if rest, err := io.ReadAll(reader); err != nil || string(rest) != "data: 2\n" {
		t.Fatalf("rest %q (%v)", rest, err)
	}
}

// Caddy limits how long a connection may stall to a minute. Neither a silent
// WebSocket (a job that waits for its owner) nor a slow answer counts.
func TestIdentityIngressToleratesSilence(t *testing.T) {
	if testing.Short() {
		t.Skip("takes more than a minute")
	}
	t.Parallel()
	const silence = 65 * time.Second
	slow := startIngressHandler(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(silence)
		w.WriteHeader(http.StatusNoContent)
	})
	p := startIngress(t, ingressOptions{kratos: slow, oathkeeper: startIngressEcho(t)})
	webSocket := dialIngressWebSocket(t, p.oathkeeper)
	conn := dialIngress(t, p.kratos)
	_ = conn.SetDeadline(time.Now().Add(silence + ingressTimeout))
	if _, err := io.WriteString(conn, rawIngressRequest("POST", "/", "body", "Origin: "+ingressOrigin)); err != nil {
		t.Fatal(err)
	}
	if response := readIngressResponse(t, bufio.NewReader(conn), "POST"); response.Status != http.StatusNoContent {
		t.Errorf("status %d", response.Status)
	}
	echoIngressWebSocket(t, webSocket, websocket.TextMessage, []byte("still there"))
}

// No log line may carry anything a request or response contained, except the
// fields the origin check chooses.
func TestIdentityIngressLogsNoSecrets(t *testing.T) {
	t.Parallel()
	const secret = "S3CRET"
	secretHeaders := []string{
		"Cookie: ory_kratos_session=" + secret, "Authorization: Bearer " + secret, "X-Upload-Code: " + secret,
		"X-Session-Token: " + secret, "Referer: https://toolbox.example.com/?code=" + secret, "X-Forwarded-For: " + secret,
	}
	upstream := startIngressHandler(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Set-Cookie", "ory_kratos_session="+secret)
		w.Header().Set("Location", "https://toolbox.example.com/?code="+secret)
		if strings.HasPrefix(r.URL.Path, "/abort") {
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, secret)
			_ = http.NewResponseController(w).Flush()
			panic(http.ErrAbortHandler)
		}
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, secret)
	})
	for _, mode := range []string{"log", "enforce"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			working := startIngress(t, ingressOptions{kratos: upstream, oathkeeper: upstream, mode: mode})
			broken := startIngress(t, ingressOptions{mode: mode}) // no upstream listens
			for _, p := range []*ingressProcess{working, broken} {
				for _, address := range []string{p.kratos, p.oathkeeper} {
					for _, raw := range []string{
						rawIngressRequest("GET", "/ios/script/"+secret+"/upload?code="+secret, "", secretHeaders...),
						rawIngressRequest("POST", "/self-service/login?flow="+secret, "password="+secret, append(secretHeaders, "Origin: "+ingressOrigin)...),
						rawIngressRequest("POST", "/self-service/login?flow="+secret, "password="+secret, secretHeaders...),
						rawIngressRequest("POST", "/"+secret, "", append(secretHeaders, "Origin: https://user:"+secret+"@evil.example", "Content-Length: 0")...),
						rawIngressRequest("DELETE", "/sessions/"+secret, "", append(secretHeaders, "Origin: "+secret)...),
						rawIngressRequest("GET", "/"+secret, "", append(secretHeaders, "Upgrade: websocket", "Connection: Upgrade")...),
					} {
						response := sendIngress(t, address, raw)
						if p == broken && response.Status != http.StatusBadGateway && response.Status != http.StatusForbidden {
							t.Errorf("status %d without an upstream", response.Status)
						}
					}
				}
			}
			// An answer that breaks off, an upload that breaks off, and bytes
			// that are not HTTP.
			for _, raw := range []string{
				rawIngressRequest("GET", "/abort/"+secret+"?code="+secret, "", secretHeaders...),
				rawIngressRequest("POST", "/"+secret, "", append(secretHeaders, "Origin: "+ingressOrigin, "Content-Length: 100")...) + secret,
				secret + "\r\n\r\n",
				rawIngressRequest("GET", "/", "", "Bad Header "+secret+": "+secret),
			} {
				conn := dialIngress(t, working.kratos)
				if _, err := io.WriteString(conn, raw); err != nil {
					t.Fatal(err)
				}
				_ = conn.(*net.TCPConn).CloseWrite()
				_, _ = io.Copy(io.Discard, conn)
			}

			// 2 refusable requests on each Kratos listener besides the last.
			working.output.waitForOriginChecks(t, 3)
			broken.output.waitForOriginChecks(t, 3)
			failures := broken.output.entries(func(entry map[string]any) bool {
				return entry["level"] == "error" && strings.Contains(fmt.Sprint(entry["msg"]), "connection refused")
			})
			if len(failures) == 0 {
				t.Error("an unreachable upstream leaves no trace in the log")
			}
			for name, p := range map[string]*ingressProcess{"working": working, "broken": broken} {
				if strings.Contains(p.output.String(), secret) {
					t.Errorf("the log of the %s ingress contains the secret", name)
				}
			}
		})
	}
}

// The ingress has to come up whatever the state of what is behind it, find an
// upstream that appears later, and never go through an outbound proxy.
func TestIdentityIngressDependsOnNothing(t *testing.T) {
	t.Parallel()
	port := freeIngressPort(t)
	proxied := startIngressHandler(t, func(http.ResponseWriter, *http.Request) {
		t.Error("the request went to the outbound proxy")
	})
	// Go never proxies requests to loopback addresses; 0.0.0.0 is not one, and
	// connecting to it reaches this machine all the same.
	p := prepareIngress(t, ingressOptions{oathkeeper: "0.0.0.0:" + port})
	p.start(t, "HTTP_PROXY=http://"+proxied, "http_proxy=http://"+proxied, "HTTPS_PROXY=http://"+proxied)
	if response := sendIngress(t, p.oathkeeper, rawIngressRequest("GET", "/", "")); response.Status != http.StatusBadGateway {
		t.Errorf("status %d without an upstream", response.Status)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	if response := sendIngress(t, p.oathkeeper, rawIngressRequest("GET", "/", "")); response.Status != http.StatusNoContent {
		t.Errorf("status %d once the upstream is up", response.Status)
	}
}

func TestIdentityIngressRejectsInvalidConfiguration(t *testing.T) {
	t.Parallel()
	p := prepareIngress(t, ingressOptions{})
	validate := func(extra ...string) (string, error) {
		output, err := p.command(ingressCaddy(t), []string{"validate", "--config", "Caddyfile", "--adapter", "caddyfile"}, extra...).CombinedOutput()
		return string(output), err
	}
	if output, err := validate(); err != nil {
		t.Fatalf("the configuration is invalid: %v\n%s", err, output)
	}
	for _, variable := range []string{
		"IDENTITY_INGRESS_ALLOWED_ORIGINS=",
		"IDENTITY_INGRESS_ORIGIN_CHECK=",
		"IDENTITY_INGRESS_ORIGIN_CHECK=off",
		"IDENTITY_INGRESS_ORIGIN_CHECK=Enforce",
		"IDENTITY_INGRESS_ORIGIN_CHECK=log enforce",
		"IDENTITY_INGRESS_ORIGIN_CHECK=*",
		"IDENTITY_INGRESS_ORIGIN_CHECK=log*",
		"IDENTITY_INGRESS_ORIGIN_CHECK=enforc?",
		"IDENTITY_INGRESS_ORIGIN_CHECK=[le]*",
	} {
		if output, err := validate(variable); err == nil {
			t.Errorf("%s is accepted:\n%s", variable, output)
		}
	}

	source, err := os.ReadFile(filepath.Join(p.directory, "Caddyfile"))
	if err != nil {
		t.Fatal(err)
	}
	formatted, err := p.command(ingressCaddy(t), []string{"fmt", "Caddyfile"}).Output()
	if err != nil && len(formatted) == 0 {
		t.Fatalf("caddy fmt: %v", err)
	}
	if !bytes.Equal(formatted, source) {
		t.Error("Caddyfile is not formatted; run caddy fmt --overwrite")
	}
}

func TestIdentityIngressReload(t *testing.T) {
	t.Parallel()
	stub, echo := startIngressUploadStub(t), startIngressEcho(t)
	p := startIngress(t, ingressOptions{kratos: stub.address, oathkeeper: echo})
	reload := func(arguments ...string) (string, error) {
		output, err := p.command("sh", append([]string{filepath.Join(p.directory, "reload.sh")}, arguments...)).CombinedOutput()
		return string(output), err
	}
	status := func() int {
		return sendIngress(t, p.kratos, rawIngressRequest("POST", "/self-service/login", "", "Content-Length: 0")).Status
	}
	conn := dialIngressWebSocket(t, p.oathkeeper)

	if got := status(); got != http.StatusOK {
		t.Errorf("status %d before the reload", got)
	}

	// Switch to enforce in the middle of an upload.
	stub.upload(t, p.kratos, 8<<20, false, func() {
		output, err := reload("enforce")
		if err != nil {
			t.Fatalf("reload: %v\n%s", err, output)
		}
		if !strings.HasSuffix(output, "\norigin check: enforce\n") {
			t.Errorf("reload.sh does not state the mode:\n%s", output)
		}
		if got := status(); got != http.StatusForbidden {
			t.Errorf("status %d after the reload", got)
		}
	})
	echoIngressWebSocket(t, conn, websocket.TextMessage, []byte("across the reload"))

	// The environment of the container still says log, or nothing. A reload
	// that does not name the mode must not go back to that.
	for _, arguments := range [][]string{nil, {""}, {"off"}, {"enforc?"}, {"*"}, {"log enforce"}, {"log", "enforce"}} {
		if output, err := reload(arguments...); err == nil {
			t.Errorf("reload.sh accepts the arguments %q:\n%s", arguments, output)
		}
		if got := status(); got != http.StatusForbidden {
			t.Fatalf("status %d after reload.sh with the arguments %q", got, arguments)
		}
	}

	// A broken file changes nothing.
	path := filepath.Join(p.directory, "Caddyfile")
	source, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, append(source, []byte("\n:1 {\n\tno_such_directive\n}\n")...), 0o600); err != nil {
		t.Fatal(err)
	}
	if output, err := reload("log"); err == nil {
		t.Errorf("a broken configuration was loaded:\n%s", output)
	}
	if got := status(); got != http.StatusForbidden {
		t.Errorf("status %d after a refused reload", got)
	}
	echoIngressWebSocket(t, conn, websocket.TextMessage, []byte("after a refused reload"))

	// Repaired, it loads again: a change with the mode kept, then the way back.
	if err := os.WriteFile(path, append(source, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		mode   string
		status int
	}{{"enforce", http.StatusForbidden}, {"log", http.StatusOK}} {
		if output, err := reload(step.mode); err != nil {
			t.Fatalf("reload.sh %s: %v\n%s", step.mode, err, output)
		}
		if got := status(); got != step.status {
			t.Errorf("status %d after reload.sh %s", got, step.mode)
		}
	}
}
