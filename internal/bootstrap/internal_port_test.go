package bootstrap

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"

	"github.com/gofiber/fiber/v3"
)

func freeTestAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	return listener.Addr().String()
}

// occupiedTestAddress is an address on which something else already listens.
func occupiedTestAddress(t *testing.T) string {
	t.Helper()
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	return listener.Addr().String()
}

func newTwoPortApplication(address, internalAddress string) *Application {
	answer := func(text string) *fiber.App {
		app := fiber.New()
		app.Get("/", func(c fiber.Ctx) error { return c.SendString(text) })
		return app
	}
	return &Application{
		serverType:      "HTTP",
		shutdownTimeout: 5 * time.Second,
		fiberApp:        answer("public"),
		address:         address,
		listenConfig:    fiber.ListenConfig{DisableStartupMessage: true},
		internalApp:     answer("internal"),
		internalAddress: internalAddress,
	}
}

func getTestAnswer(t *testing.T, address, path string) string {
	t.Helper()
	client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		resp, err := client.Get("http://" + address + path)
		if err != nil {
			if time.Now().After(deadline) {
				t.Error(err)
				return ""
			}
			continue
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Error(err)
		}
		return string(body)
	}
}

func assertNothingListens(t *testing.T, address string) {
	t.Helper()
	if conn, err := net.Dial("tcp4", address); err == nil {
		_ = conn.Close()
		t.Errorf("something still listens on %s", address)
	}
}

func TestApplicationServesAndStopsBothPorts(t *testing.T) {
	address, internalAddress := freeTestAddress(t), freeTestAddress(t)
	application := newTwoPortApplication(address, internalAddress)
	entered, release := make(chan struct{}), make(chan struct{})
	application.internalApp.Get("/slow", func(c fiber.Ctx) error {
		close(entered)
		<-release
		return c.SendString("finished")
	})
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- application.Serve(ctx) }()

	if got := getTestAnswer(t, address, "/"); got != "public" {
		t.Errorf("backend.port answers %q", got)
	}
	if got := getTestAnswer(t, internalAddress, "/"); got != "internal" {
		t.Errorf("backend.internal_port answers %q", got)
	}

	// The shutdown lets a request on the internal port finish.
	slow := make(chan string, 1)
	go func() { slow <- getTestAnswer(t, internalAddress, "/slow") }()
	<-entered
	cancel()
	select {
	case err := <-served:
		t.Fatalf("Serve returned during a request: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if got := <-slow; got != "finished" {
		t.Errorf("the request during the shutdown got %q", got)
	}
	if err := <-served; err != nil {
		t.Errorf("Serve: %v", err)
	}
	if err := application.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	assertNothingListens(t, address)
	assertNothingListens(t, internalAddress)
}

func TestApplicationDoesNotStartWithoutItsInternalPort(t *testing.T) {
	address, internalAddress := freeTestAddress(t), occupiedTestAddress(t)
	application := newTwoPortApplication(address, internalAddress)
	if err := application.Serve(t.Context()); err == nil || !strings.Contains(err.Error(), "start internal HTTP server: listen on "+internalAddress) {
		t.Errorf("Serve: %v", err)
	}
	assertNothingListens(t, address)
	if err := application.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
}

// The internal server is up before the other one fails, and must be gone
// before Close releases what its handlers use.
func TestApplicationStopsTheInternalPortWhenTheOtherFails(t *testing.T) {
	address, internalAddress := occupiedTestAddress(t), freeTestAddress(t)
	application := newTwoPortApplication(address, internalAddress)
	application.addResourceCloser("database", func() error {
		assertNothingListens(t, internalAddress)
		return nil
	})
	if err := application.Serve(t.Context()); err == nil || !strings.Contains(err.Error(), "listen on "+address) {
		t.Errorf("Serve: %v", err)
	}
	if err := application.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	assertNothingListens(t, internalAddress)
}

// A backend that no longer hears the identity services must not go on as if
// nothing had happened: Serve ends with an error, so that it is restarted.
func TestApplicationStopsWhenTheInternalServerEnds(t *testing.T) {
	address, internalAddress := freeTestAddress(t), freeTestAddress(t)
	application := newTwoPortApplication(address, internalAddress)
	served := make(chan error, 1)
	go func() { served <- application.Serve(t.Context()) }()
	for _, listening := range []string{address, internalAddress} {
		getTestAnswer(t, listening, "/")
	}
	if err := application.internalApp.ShutdownWithTimeout(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-served:
		if err == nil || !strings.Contains(err.Error(), "internal HTTP server stopped") {
			t.Errorf("Serve: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the backend goes on without its internal port")
	}
	if err := application.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	assertNothingListens(t, address)
}

func TestInternalPortIsOffByDefault(t *testing.T) {
	for port, want := range map[int]bool{0: false, 16667: true} {
		cfg := harukiConfig.Config{}
		cfg.Backend.InternalPort = port
		application, resources := &Application{}, &applicationResources{}
		if err := resources.acquireHTTPResources(cfg, application); err != nil {
			t.Fatal(err)
		}
		if got := resources.internalApp != nil; got != want {
			t.Errorf("internal port %d: second server %v, want %v", port, got, want)
		}
		if err := application.closeResources(); err != nil {
			t.Error(err)
		}
	}
}

// A path that takes a game document on the other port takes none here.
func TestInternalPortTakesNoLargeBodies(t *testing.T) {
	app, closeLog, err := newInternalFiberApp(harukiConfig.Config{UploadLimits: harukiConfig.UploadLimitsConfig{MaxBodyMiB: 14}})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = closeLog() }()
	app.Use(func(c fiber.Ctx) error { return c.SendStatus(http.StatusNoContent) })
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- app.Listener(listener, fiber.ListenConfig{DisableStartupMessage: true}) }()
	t.Cleanup(func() {
		if err := app.ShutdownWithTimeout(time.Second); err != nil {
			t.Error(err)
		}
		if err := <-served; err != nil {
			t.Error(err)
		}
	})
	const path = "/api/manual/jp/1/suite/upload"
	address := listener.Addr().String()
	for _, chunked := range []bool{false, true} {
		if status := oversizedRequestStatus(t, address, http.MethodPost, path, defaultRequestBodyLimit+1, chunked); status != http.StatusRequestEntityTooLarge {
			t.Errorf("chunked=%v: status %d", chunked, status)
		}
	}
	resp, err := http.Post("http://"+address+path, "application/json", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Errorf("a small body: status %d", resp.StatusCode)
	}
}
