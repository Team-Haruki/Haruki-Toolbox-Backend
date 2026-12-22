package usergamebindings

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	platformAuthHeader "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/authheader"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
)

func TestBindingCheck(t *testing.T) {
	const token = "binding-check-test-token"
	helper, db, ctx := newDefaultBindingTestHelper(t, t.Name())
	for _, id := range []string{"owner", "other", "banned"} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").SetKratosIdentityID("identity-" + id).SetBanned(id == "banned").ExecX(ctx)
	}
	bind := func(owner, server, gameUserID string, verified bool) {
		db.GameAccountBinding.Create().SetServer(server).SetGameUserID(gameUserID).SetVerified(verified).SetUserID(owner).ExecX(ctx)
	}
	bind("owner", "jp", "1001", true)
	bind("owner", "jp", "1002", false)
	bind("other", "en", "1001", true)
	bind("banned", "jp", "1003", true)

	sum := sha256.Sum256([]byte(token))
	hash, err := platformAuthHeader.ParseTokenHash("test", hex.EncodeToString(sum[:]))
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	app := fiber.New()
	helper.Router = app
	RegisterBindingCheckRoute(helper, BindingCheckRouteOptions{Token: hash, Logger: harukiLogger.NewLogger("test", "DEBUG", &logs)})
	ask := func(authorization, body string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, BindingCheckPath, strings.NewReader(body))
		if authorization != "" {
			req.Header.Set(fiber.HeaderAuthorization, authorization)
		}
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		answer, _ := io.ReadAll(resp.Body)
		if resp.Header.Get(fiber.HeaderCacheControl) != "no-store" {
			t.Errorf("the answer to %s may be cached", body)
		}
		return resp.StatusCode, strings.TrimSpace(string(answer))
	}
	question := func(identity, server, gameUserID string) string {
		return `{"identity_id":"` + identity + `","server":"` + server + `","game_user_id":"` + gameUserID + `"}`
	}

	const yes, no = `{"bound":true}`, `{"bound":false}`
	for _, tc := range []struct{ name, identity, server, gameUserID, want string }{
		{"own account", "identity-owner", "jp", "1001", yes},
		{"padded IDs", " identity-owner ", "jp", " 1001 ", yes},
		{"same ID on another server", "identity-owner", "en", "1001", no},
		{"account of somebody else", "identity-other", "jp", "1001", no},
		{"ownership never proven", "identity-owner", "jp", "1002", no},
		{"banned user", "identity-banned", "jp", "1003", no},
		{"unknown identity", "identity-nobody", "jp", "1001", no},
		{"local user ID instead of the identity", "owner", "jp", "1001", no},
		{"account nobody has bound", "identity-owner", "jp", "9999", no},
		{"no game account ID at all", "identity-owner", "jp", "me", no},
	} {
		if status, body := ask("Bearer "+token, question(tc.identity, tc.server, tc.gameUserID)); status != fiber.StatusOK || body != tc.want {
			t.Errorf("%s: %d %s, want %s", tc.name, status, body, tc.want)
		}
	}

	for _, body := range []string{"", "[]", `{}`, question("", "jp", "1001"), question("identity-owner", "", "1001"), question("identity-owner", "xx", "1001"), question("identity-owner", "jp", "")} {
		if status, answer := ask("Bearer "+token, body); status != fiber.StatusBadRequest || answer != `{"error":"invalid_request"}` {
			t.Errorf("question %q: %d %s, want 400", body, status, answer)
		}
	}
	for _, authorization := range []string{"", token, "Bearer another-token", "Basic " + token} {
		if status, answer := ask(authorization, question("identity-owner", "jp", "1001")); status != fiber.StatusUnauthorized || answer != `{"error":"unauthorized"}` {
			t.Errorf("authorization %q: %d %s, want 401", authorization, status, answer)
		}
	}

	// A ban and an unbinding count at once, and a broken database is not a no.
	db.User.UpdateOneID("owner").SetBanned(true).ExecX(ctx)
	if _, body := ask("Bearer "+token, question("identity-owner", "jp", "1001")); body != no {
		t.Errorf("after the ban: %s", body)
	}
	db.User.UpdateOneID("owner").SetBanned(false).ExecX(ctx)
	if _, body := ask("Bearer "+token, question("identity-owner", "jp", "1001")); body != yes {
		t.Errorf("after the ban was lifted: %s", body)
	}
	_ = db.Close()
	if status, body := ask("Bearer "+token, question("identity-owner", "jp", "1001")); status != fiber.StatusServiceUnavailable || body != `{"error":"temporarily_unavailable"}` {
		t.Errorf("without the database: %d %s, want 503", status, body)
	}
	if text := logs.String(); strings.Contains(text, token) || strings.Contains(text, "another-token") || strings.Contains(text, "identity-") {
		t.Errorf("the log names a credential or an identity: %s", text)
	}
}
