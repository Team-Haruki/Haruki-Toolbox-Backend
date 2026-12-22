package bootstrap

import (
	"bytes"
	"compress/gzip"
	"net/http/httptest"
	"strings"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"

	"github.com/gofiber/fiber/v3"
)

func gzipped(t *testing.T, body []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := gzip.NewWriter(&out)
	if _, err := w.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// A few hundred bytes of nested gzip decode to the whole BodyLimit, so an
// encoded body has to be refused before any handler can ask for it.
func TestEncodedRequestBodyIsRefusedBeforeHandlers(t *testing.T) {
	app, closeLog, err := newFiberApp(harukiConfig.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer closeLog()
	reached, decoded := false, 0
	handler := func(c fiber.Ctx) error {
		reached, decoded = true, len(c.Body())
		return c.SendStatus(fiber.StatusNoContent)
	}
	for _, path := range []string{"/ios/proxy/x", "/api/ios/script/x/upload", "/api/other"} {
		app.All(path, handler)
	}
	bomb := gzipped(t, gzipped(t, make([]byte, 1<<20)))
	plain := []byte("plain body")

	for name, tc := range map[string]struct {
		encodings []string
		body      []byte
		refused   bool
	}{
		"nested in one field":       {[]string{"gzip, gzip"}, bomb, true},
		"nested in repeated fields": {[]string{"gzip", "gzip"}, bomb, true},
		"hidden behind identity":    {[]string{"identity", "gzip"}, gzipped(t, plain), true},
		"upper case":                {[]string{"GZIP"}, gzipped(t, plain), true},
		"unknown coding":            {[]string{"zstd"}, plain, true},
		"no field":                  {nil, plain, false},
		"identity":                  {[]string{"identity"}, plain, false},
	} {
		for _, path := range []string{"/ios/proxy/x", "/api/ios/script/x/upload", "/api/other"} {
			for _, method := range []string{fiber.MethodPost, fiber.MethodPut, fiber.MethodPatch, fiber.MethodDelete} {
				reached, decoded = false, 0
				req := httptest.NewRequest(method, path, bytes.NewReader(tc.body))
				for _, encoding := range tc.encodings {
					req.Header.Add(fiber.HeaderContentEncoding, encoding)
				}
				resp, err := app.Test(req)
				if err != nil {
					t.Fatal(err)
				}
				resp.Body.Close()
				if tc.refused {
					if resp.StatusCode != fiber.StatusUnsupportedMediaType || reached {
						t.Errorf("%s %s, %s: status %d, handler reached %v (%d bytes)", method, path, name, resp.StatusCode, reached, decoded)
					}
				} else if resp.StatusCode != fiber.StatusNoContent || decoded != len(tc.body) {
					t.Errorf("%s %s, %s: status %d, %d bytes", method, path, name, resp.StatusCode, decoded)
				}
			}
		}
	}
	if !strings.HasPrefix(string(bomb), "\x1f\x8b") {
		t.Fatal("the test body is not gzip")
	}
}
