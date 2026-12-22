package api

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
	"github.com/google/uuid"
)

func requestWithID(t *testing.T, clientID string, handler fiber.Handler) *http.Response {
	t.Helper()
	app := fiber.New()
	app.Get("/", AssignRequestID, handler)
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	if clientID != "" {
		req.Header.Set("X-Request-ID", clientID)
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp
}

func TestRequestIDIsTheServersOwn(t *testing.T) {
	sent := uuid.NewString()
	seen := map[string]bool{sent: true}
	for range 3 {
		var first, second string
		resp := requestWithID(t, sent, func(c fiber.Ctx) error {
			first, second = RequestID(c), RequestID(c)
			return c.SendStatus(fiber.StatusNoContent)
		})
		if _, err := uuid.Parse(first); err != nil || seen[first] {
			t.Errorf("request ID %q repeats or is no UUID: %v", first, err)
		}
		seen[first] = true
		if second != first || !reflect.DeepEqual(resp.Header.Values("X-Request-ID"), []string{first}) {
			t.Errorf("request ID %q, then %q, answered %v", first, second, resp.Header.Values("X-Request-ID"))
		}
	}
}

func TestClientRequestIDIsCleanedAndShortened(t *testing.T) {
	for sent, want := range map[string]string{
		"":                                     "",
		"2f1c0c3e-7a53-4f0d-9d53-0d2a5b1c7e11": "2f1c0c3e-7a53-4f0d-9d53-0d2a5b1c7e11",
		"trace_1.A":                            "trace_1.A",
		`a b"c] 200 - GET /x=\d%0a;<e>`:        "abc200-GETxd0ae",
		"\u8bf7\u6c42":                         "",
		strings.Repeat("ab/", 100):             strings.Repeat("ab", 32),
	} {
		var got string
		requestWithID(t, sent, func(c fiber.Ctx) error {
			got = ClientRequestID(c)
			return nil
		})
		if got != want {
			t.Errorf("client request ID %q became %q, want %q", sent, got, want)
		}
	}
}

func TestSystemLogEntryKeepsBothRequestIDsApart(t *testing.T) {
	for _, tc := range []struct {
		sent           string
		metadata, want map[string]any
	}{
		{"", nil, nil},
		{"", map[string]any{"a": 1}, map[string]any{"a": 1}},
		{"client 1", nil, map[string]any{"clientRequestId": "client1"}},
		{"client 1", map[string]any{"a": 1}, map[string]any{"a": 1, "clientRequestId": "client1"}},
	} {
		before := len(tc.metadata)
		var entry SystemLogEntry
		resp := requestWithID(t, tc.sent, func(c fiber.Ctx) error {
			entry = BuildSystemLogEntryFromFiber(c, "user.login", SystemLogResultSuccess, nil, nil, tc.metadata)
			return nil
		})
		if entry.RequestID == nil || *entry.RequestID != resp.Header.Get("X-Request-ID") {
			t.Errorf("sent %q: request ID %v, answered %q", tc.sent, entry.RequestID, resp.Header.Get("X-Request-ID"))
		}
		if !reflect.DeepEqual(entry.Metadata, tc.want) {
			t.Errorf("sent %q: metadata %v, want %v", tc.sent, entry.Metadata, tc.want)
		}
		if len(tc.metadata) != before {
			t.Errorf("sent %q: the metadata of the caller changed", tc.sent)
		}
	}
}
