package api

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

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

func TestLogInternalErrors(t *testing.T) {
	broken := errors.New("dial tcp: connection refused")
	const answer = `{"status":500,"message":"it failed"}`
	tests := []struct {
		name    string
		handler fiber.Handler
		status  int
		body    string
		log     string // what follows the route; empty: no line
	}{
		{"ErrorInternal", func(c fiber.Ctx) error { return ErrorInternal(c, broken, "it failed") }, 500, answer, "it failed: dial tcp: connection refused"},
		{"ErrorInternal without a cause", func(c fiber.Ctx) error { return ErrorInternal(c, nil, "it failed") }, 500, answer, "it failed: no cause was given"},
		{"InternalError through RespondError", func(c fiber.Ctx) error {
			return RespondError(c, InternalError(c, broken, "it failed"))
		}, 500, answer, "it failed: dial tcp: connection refused"},
		{"InternalError with another message in the answer", func(c fiber.Ctx) error {
			return ErrorInternal(c, InternalError(c, broken, "query failed"), "it failed")
		}, 500, answer, "query failed: dial tcp: connection refused"},
		{"InternalError left to Fiber", func(c fiber.Ctx) error { return InternalError(c, broken, "it failed") }, 500, "it failed", "it failed: dial tcp: connection refused"},
		{"error left to Fiber", func(fiber.Ctx) error { return broken }, 500, "dial tcp: connection refused", "dial tcp: connection refused"},
		{"cause in the error", func(fiber.Ctx) error {
			return fmt.Errorf("%w: %w", fiber.NewError(500, "it failed"), broken)
		}, 500, "it failed: dial tcp: connection refused", "it failed: dial tcp: connection refused"},
		{"SetErrorCause", func(c fiber.Ctx) error {
			SetErrorCause(c, broken)
			return c.Status(500).SendString("own body")
		}, 500, "own body", "dial tcp: connection refused"},
		{"SetErrorCause without a cause keeps the earlier one", func(c fiber.Ctx) error {
			SetErrorCause(c, broken)
			SetErrorCause(c, nil)
			return c.Status(500).SendString("own body")
		}, 500, "own body", "dial tcp: connection refused"},
		{"no cause", func(c fiber.Ctx) error { return c.Status(500).SendString("own body") }, 500, "own body", "no cause was given"},
		{"redacted", func(c fiber.Ctx) error {
			return ErrorInternal(c, errors.New("postgres://app:hunter22@db/app:\nsome.body@example.com"), "it failed")
		}, 500, answer, "it failed: postgres://<redacted>@db/app: <redacted>"},
		{"cut", func(c fiber.Ctx) error {
			return ErrorInternal(c, errors.New(strings.Repeat("x", 5000)), "it failed")
		}, 500, answer, "it failed: " + strings.Repeat("x", maxLoggedCauseBytes-len("it failed: "))},
		{"another status", func(c fiber.Ctx) error {
			SetErrorCause(c, broken)
			return c.Status(502).SendString("own body")
		}, 502, "own body", ""},
		{"another status left to Fiber", func(fiber.Ctx) error { return fiber.NewError(404, "gone") }, 404, "gone", ""},
		{"success", func(c fiber.Ctx) error { return c.SendString("fine") }, 200, "fine", ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			out := captureDefaultLog(t)
			app := fiber.New()
			app.Use(LogInternalErrors)
			app.Post("/codes/:code", test.handler)
			response, err := app.Test(httptest.NewRequest(fiber.MethodPost, "/codes/FAKEcode?token=FAKEtoken", nil))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if response.StatusCode != test.status || string(body) != test.body {
				t.Errorf("answer = %d %s, want %d %s", response.StatusCode, body, test.status, test.body)
			}
			if test.log == "" {
				if out.Len() != 0 {
					t.Errorf("log = %q, want none", out)
				}
				return
			}
			if !strings.HasSuffix(out.String(), "500 POST /codes/:code request_id="+response.Header.Get("X-Request-ID")+": "+test.log+"\n") || response.Header.Get("X-Request-ID") == "" || strings.Count(out.String(), "\n") != 1 {
				t.Errorf("log = %q, want one line with %q", out, test.log)
			}
		})
	}
}
