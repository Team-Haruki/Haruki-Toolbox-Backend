package bootstrap

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"

	"github.com/gofiber/fiber/v3"
)

// startRefusalServer serves the production Fiber setup on a real port and
// returns its address and the path of its access log.
func startRefusalServer(t *testing.T, readTimeoutSeconds, writeTimeoutSeconds int) (string, string) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "access.log")
	var cfg harukiConfig.Config
	cfg.Backend.AccessLog = "${status} ${method} ${path}\n"
	cfg.Backend.AccessLogPath = logPath
	cfg.Backend.ReadTimeoutSeconds = readTimeoutSeconds
	cfg.Backend.WriteTimeoutSeconds = writeTimeoutSeconds
	app, closeLog, err := newFiberApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	app.Post("/api/other", func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() {
		_ = app.Shutdown()
		<-served
		_ = closeLog()
	})
	return ln.Addr().String(), logPath
}

// expectLogged looks for lines that start with a status. fasthttp has cleared
// the method and path of some refused requests by then.
func expectLogged(t *testing.T, logPath, status string, times int) {
	t.Helper()
	var got string
	for range 100 {
		raw, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if got = string(raw); strings.Count(got, status+" ") == times && strings.Count(got, "\n") == times {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("want %d lines with status %s in the access log:\n%s", times, status, got)
}

// Every hop has to see the 413: the sender finishes its body first, and neither
// the proxies nor the client meet a connection that was reset.
func TestTooLargeRequestIsAnsweredThroughProxies(t *testing.T) {
	addr, logPath := startRefusalServer(t, 0, 0)
	target, _ := url.Parse("http://" + addr)
	inner := httptest.NewServer(httputil.NewSingleHostReverseProxy(target))
	defer inner.Close()
	innerURL, _ := url.Parse(inner.URL)
	outer := httptest.NewServer(httputil.NewSingleHostReverseProxy(innerURL))
	defer outer.Close()

	body := make([]byte, 5<<20)
	requests := 0
	for name, base := range map[string]string{"direct": target.String(), "one proxy": inner.URL, "two proxies": outer.URL} {
		for _, chunked := range []bool{false, true} {
			for range 4 {
				var reader io.Reader = bytes.NewReader(body)
				if chunked {
					reader = io.MultiReader(reader)
				}
				requests++
				resp, err := http.Post(base+"/api/other", "application/octet-stream", reader)
				if err != nil {
					t.Fatalf("%s, chunked %v: %v", name, chunked, err)
				}
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusRequestEntityTooLarge {
					t.Fatalf("%s, chunked %v: status %d", name, chunked, resp.StatusCode)
				}
			}
		}
	}
	expectLogged(t, logPath, "413", requests)
}

// openRequest sends only the head of a request.
func openRequest(t *testing.T, addr string, contentLength int) net.Conn {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := fmt.Fprintf(conn, "POST /api/other HTTP/1.1\r\nHost: test\r\nContent-Length: %d\r\n\r\n", contentLength); err != nil {
		t.Fatal(err)
	}
	return conn
}

func answerWithin(t *testing.T, conn net.Conn, limit time.Duration) (int, time.Duration) {
	t.Helper()
	start := time.Now()
	_ = conn.SetReadDeadline(start.Add(limit))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer within %v: %v", limit, err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode, time.Since(start)
}

// A sender that stops, or announces more than is ever thrown away, does not
// hold the connection.
func TestTooLargeRequestDoesNotHoldTheConnection(t *testing.T) {
	addr, _ := startRefusalServer(t, 0, 0)
	if status, took := answerWithin(t, openRequest(t, addr, 5<<20), 2*maxDiscardStall); status != http.StatusRequestEntityTooLarge || took < maxDiscardStall/2 {
		t.Errorf("stalled body: status %d after %v", status, took)
	}
	if status, took := answerWithin(t, openRequest(t, addr, maxDiscardedBody+1), maxDiscardStall); status != http.StatusRequestEntityTooLarge || took > maxDiscardStall/2 {
		t.Errorf("body above the cap: status %d after %v", status, took)
	}
	// More stalled senders than places: those without one are answered at once.
	took := make(chan time.Duration, 2*concurrentDiscards)
	for range cap(took) {
		conn := openRequest(t, addr, 5<<20)
		go func() {
			start := time.Now()
			_ = conn.SetReadDeadline(start.Add(2 * maxDiscardStall))
			if resp, err := http.ReadResponse(bufio.NewReader(conn), nil); err != nil || resp.StatusCode != http.StatusRequestEntityTooLarge {
				t.Errorf("answer = %v, %v", resp, err)
			}
			took <- time.Since(start)
		}()
	}
	atOnce := 0
	for range cap(took) {
		if <-took < maxDiscardStall/2 {
			atOnce++
		}
	}
	if atOnce != concurrentDiscards {
		t.Errorf("%d senders were answered at once, want %d", atOnce, concurrentDiscards)
	}
}

// The write deadline of an earlier answer on the same connection may be over
// by the time a request is refused.
func TestRefusalOnAReusedConnection(t *testing.T) {
	addr, _ := startRefusalServer(t, 0, 1)
	conn := openRequest(t, addr, 0)
	reader := bufio.NewReader(conn)
	if resp, err := http.ReadResponse(reader, nil); err != nil || resp.StatusCode != http.StatusNoContent {
		t.Fatalf("first answer = %v, %v", resp, err)
	}
	if _, err := io.WriteString(conn, "POST /api/other HTTP/1.1\r\nHost: test\r\nContent-Length: 5242880\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(2 * maxDiscardStall))
	if resp, err := http.ReadResponse(reader, nil); err != nil || resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("refusal = %v, %v", resp, err)
	}
}

func TestUnfinishedRequestIsLoggedWithItsStatus(t *testing.T) {
	addr, logPath := startRefusalServer(t, 1, 0)
	if status, _ := answerWithin(t, openRequest(t, addr, 100), 5*time.Second); status != http.StatusRequestTimeout {
		t.Fatalf("status = %d", status)
	}
	expectLogged(t, logPath, "408", 1)
}

// A request that cannot be read is answered without anything of it. A proxy in
// front adds headers that the sender must not see, and the text of the error
// that fasthttp returns quotes what it has received.
//
// Which requests count as unreadable, and with which status, changes between
// versions of fasthttp. So a case without a status may be answered with any
// refusal, or be routed and find nothing at its path.
func TestRefusedRequestsAreAnsweredWithoutTheirBytes(t *testing.T) {
	addr, _ := startRefusalServer(t, 1, 5)
	const added = "added-by-the-proxy-0123456789"
	tail := "Host: test\r\nX-Added: " + added + "\r\n\r\n"
	for name, test := range map[string]struct {
		head   string
		status int
	}{
		"no version":               {"GET /api/sent-by-somebody\r\n", 0},
		"a space in the target":    {"GET /api/sent-by /somebody HTTP/1.1\r\n", 0},
		"a hash in the target":     {"GET /api/sent-by#somebody HTTP/1.1\r\n", 0},
		"a line without a name":    {"GET /api/sent-by-somebody HTTP/1.1\r\nsent by somebody\r\n", 0},
		"a length in letters":      {"POST /api/sent-by-somebody HTTP/1.1\r\nContent-Length: many\r\n", 0},
		"two lengths":              {"POST /api/sent-by-somebody HTTP/1.1\r\nContent-Length: 1\r\nContent-Length: 2\r\n", 0},
		"two types":                {"POST /api/sent-by-somebody HTTP/1.1\r\nContent-Type: sent-by/somebody\r\nContent-Type: somebody/else\r\nContent-Length: 0\r\n", 0},
		"two hosts":                {"GET /api/sent-by-somebody HTTP/1.1\r\nHost: sent-by-somebody\r\n", 0},
		"an unknown encoding":      {"POST /api/sent-by-somebody HTTP/1.1\r\nTransfer-Encoding: sent-by-somebody\r\n", 0},
		"a length and an encoding": {"POST /api/sent-by-somebody HTTP/1.1\r\nContent-Length: 4\r\nTransfer-Encoding: chunked\r\n", 0},
		"too large":                {"POST /api/sent-by-somebody HTTP/1.1\r\nContent-Length: 999999999999\r\n", 413},
		"a head that is too long":  {"GET /api/sent-by-somebody HTTP/1.1\r\nX-Long: " + strings.Repeat("a", 2*requestHeaderBufferSize) + "\r\n", 431},
		"never finished":           {"POST /api/other HTTP/1.1\r\nContent-Length: 10\r\nX-Sent: sent-by-somebody\r\n", 408},
	} {
		t.Run(name, func(t *testing.T) {
			conn, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			if _, err := conn.Write([]byte(test.head + tail)); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if want := test.status; resp.StatusCode < 400 || want != 0 && resp.StatusCode != want || string(body) != http.StatusText(resp.StatusCode) {
				t.Errorf("answered %d %q, want status %d (0: any refusal) and its name as the body", resp.StatusCode, body, want)
			}
			var head strings.Builder
			_ = resp.Header.Write(&head)
			for _, sent := range []string{added, "sent-by", "somebody", "X-Added"} {
				if strings.Contains(head.String()+string(body), sent) {
					t.Errorf("the answer has %q of the request: %q %q", sent, head.String(), body)
				}
			}
		})
	}
}
