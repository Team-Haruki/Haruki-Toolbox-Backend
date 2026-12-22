package bootstrap

import (
	"bytes"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

// captureDefaultLog sends the process logger to a buffer for one test.
func captureDefaultLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var out bytes.Buffer
	previous := harukiLogger.DefaultLogger
	harukiLogger.SetDefaultLogger(harukiLogger.NewLogger("Test", "INFO", &out))
	t.Cleanup(func() { harukiLogger.SetDefaultLogger(previous) })
	return &out
}

func TestHandlerPanicIsAnsweredAndLogged(t *testing.T) {
	accessLog := filepath.Join(t.TempDir(), "access.log")
	var cfg harukiConfig.Config
	cfg.Backend.AccessLog, cfg.Backend.AccessLogPath = "${method} ${path} ${status}\n", accessLog
	app, closeLog, err := newFiberApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLog()
	log := captureDefaultLog(t)
	app.Post("/api/ios/script/:upload_code/upload", func(c fiber.Ctx) error {
		c.Set(fiber.HeaderCacheControl, "public, max-age=3600")
		c.Set(fiber.HeaderSetCookie, "half=done")
		_, _ = c.WriteString(`{"half":`)
		var parsed any = string(c.Body())
		_ = parsed.(map[string]any) // what a handler does wrong with a body
		return nil
	})
	app.Get("/fine", func(c fiber.Ctx) error { return c.SendString("ok") })

	req := httptest.NewRequest(fiber.MethodPost, "/api/ios/script/FAKEuploadcode/upload?token=FAKEquerytoken", strings.NewReader("FAKEbodysecret"))
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != fiber.StatusInternalServerError || string(body) != `{"status":500,"message":"internal server error"}` {
		t.Errorf("answer = %d %s", resp.StatusCode, body)
	}
	if got := resp.Header.Get(fiber.HeaderCacheControl); got != "private, no-store" {
		t.Errorf("Cache-Control = %q", got)
	}
	if resp.Header.Get(fiber.HeaderSetCookie) != "" || resp.Header.Get(fiber.HeaderContentSecurityPolicy) == "" {
		t.Errorf("headers = %v", resp.Header)
	}

	out := log.String()
	for _, want := range []string{"POST /api/ios/script/", "interface conversion: interface {} is string", "recover_test.go"} {
		if !strings.Contains(out, want) {
			t.Errorf("log misses %q:\n%s", want, out)
		}
	}
	for _, secret := range []string{"FAKEuploadcode", "FAKEquerytoken", "FAKEbodysecret"} {
		if strings.Contains(out, secret) {
			t.Errorf("log contains %q:\n%s", secret, out)
		}
	}
	if raw, _ := os.ReadFile(accessLog); !strings.Contains(string(raw), "500") {
		t.Errorf("access log misses the request: %s", raw)
	}

	// The server goes on.
	resp, err = app.Test(httptest.NewRequest(fiber.MethodGet, "/fine", nil))
	if err != nil || resp.StatusCode != fiber.StatusOK {
		t.Fatalf("next request: %v %v", resp, err)
	}
	resp.Body.Close()
}

// A panic in a middleware is outside the inner recover.
func TestMiddlewarePanicIsAnswered(t *testing.T) {
	app := fiber.New()
	app.Use(recoverPanics)
	app.Use(func(fiber.Ctx) error { panic("middleware bug") })
	captureDefaultLog(t)
	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/", nil))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != fiber.StatusInternalServerError {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}
