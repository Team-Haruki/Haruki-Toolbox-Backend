package bootstrap

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

// Whatever becomes of a request, the ID in its answer leads to its line in the
// access log. What the client sent stands in a field of its own.
func TestEveryAnswerCarriesTheRequestIDOfItsLogLine(t *testing.T) {
	accessLog := filepath.Join(t.TempDir(), "access.log")
	var cfg harukiConfig.Config
	cfg.Backend.AccessLog = "${status} ${path} request_id=${requestID} client_request_id=${clientRequestID}\n"
	cfg.Backend.AccessLogPath = accessLog
	app, closeLog, err := newFiberApp(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLog()
	mainLog := captureDefaultLog(t)
	app.Post("/fine", func(c fiber.Ctx) error { return c.SendString("ok") })
	app.Post("/refused", func(fiber.Ctx) error { return fiber.NewError(fiber.StatusConflict, "no") })
	app.Post("/panic", func(fiber.Ctx) error { panic("bug") })
	// A proxied answer keeps the header of the server that gave it.
	app.Post("/proxied", func(c fiber.Ctx) error {
		c.Set("X-Request-ID", "upstream")
		return c.SendString("ok")
	})

	seen := map[string]bool{}
	for _, tc := range []struct{ path, encoding, clientID, logged, status string }{
		{"/fine", "", "", "-", "200"},
		{"/fine", "", "client-1", "client-1", "200"},
		{"/fine", "", "x] 500 /forged request_id=y", "x500forgedrequest_idy", "200"},
		{"/refused", "", "", "-", "409"},
		{"/unknown", "", "", "-", "404"},
		{"/panic", "", "client-2", "client-2", "500"},
		{"/fine", "gzip", "", "-", "415"},
		{"/proxied", "", "", "-", "200"},
	} {
		before, _ := os.ReadFile(accessLog)
		req := httptest.NewRequest(fiber.MethodPost, tc.path, strings.NewReader("{}"))
		if tc.encoding != "" {
			req.Header.Set("Content-Encoding", tc.encoding)
		}
		if tc.clientID != "" {
			req.Header.Set("X-Request-ID", tc.clientID)
		}
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		after, _ := os.ReadFile(accessLog)
		line := strings.TrimPrefix(string(after), string(before))

		id := resp.Header.Get("X-Request-ID")
		if tc.path == "/proxied" {
			if id != "upstream" {
				t.Errorf("the header of the other server became %q", id)
			}
			_, id, _ = strings.Cut(line, " request_id=")
			id, _, _ = strings.Cut(id, " ")
		}
		if _, err := uuid.Parse(id); err != nil || seen[id] {
			t.Errorf("%s: request ID %q repeats or is no UUID: %v", tc.path, id, err)
		}
		seen[id] = true
		if want := tc.status + " " + tc.path + " request_id=" + id + " client_request_id=" + tc.logged + "\n"; line != want {
			t.Errorf("%s: access log line %q, want %q", tc.path, line, want)
		}
		if tc.path == "/panic" && !strings.Contains(mainLog.String(), "request handler POST /panic request_id="+id+" panicked") {
			t.Errorf("the panic is not logged under %s:\n%s", id, mainLog)
		}
	}
}

func TestAnswersCarryARequestIDWithoutAnAccessLog(t *testing.T) {
	app, closeLog, err := newFiberApp(harukiConfig.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeLog()
	resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/unknown", nil))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if id := resp.Header.Get("X-Request-ID"); uuid.Validate(id) != nil {
		t.Errorf("request ID %q", id)
	}
}
