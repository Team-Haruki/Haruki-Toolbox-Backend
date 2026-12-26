package api

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gofiber/fiber/v3"
)

// identityOf answers with the identity that the handler behind it sees, and with
// what else is set.
func identityOf(c fiber.Ctx) error {
	seen := []string{c.Locals("identityID").(string)}
	for _, other := range []string{"userID", "userRole", "emailVerified"} {
		if c.Locals(other) != nil {
			seen = append(seen, other)
		}
	}
	return c.SendString(strings.Join(seen, " "))
}

func checkSessionIdentity(t *testing.T, handler *SessionHandler, name string, header map[string]string, wantStatus int, wantIdentity string) {
	t.Helper()
	app := fiber.New()
	app.Post("/", handler.VerifySessionIdentity, identityOf)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	for key, value := range header {
		req.Header.Set(key, value)
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != wantStatus || (wantStatus == fiber.StatusOK && string(body) != wantIdentity) {
		t.Errorf("%s = %d %s, want %d %s", name, resp.StatusCode, body, wantStatus, wantIdentity)
	}
}

func TestVerifySessionIdentityBehindTheAuthProxy(t *testing.T) {
	handler := NewSessionHandler(nil, "")
	handler.ConfigureAuthProxy(true, "X-Auth-Proxy-Secret", "test-fixture", "X-Kratos-Identity-Id", "", "", "", "")
	handler.ConfigureTrustedBrowserOrigins("https://toolbox.example.com")
	vouched := func(more ...string) map[string]string {
		header := map[string]string{"X-Auth-Proxy-Secret": "test-fixture", "X-Kratos-Identity-Id": "identity"}
		for i := 0; i < len(more); i += 2 {
			header[more[i]] = more[i+1]
		}
		return header
	}
	// There is no database, so nothing can depend on an account of the Toolbox.
	checkSessionIdentity(t, handler, "signed in", vouched("X-User-Email-Verified", "false", "X-User-Id", "somebody"), fiber.StatusOK, "identity")
	checkSessionIdentity(t, handler, "own page", vouched("Origin", "https://toolbox.example.com"), fiber.StatusOK, "identity")
	checkSessionIdentity(t, handler, "page of another site", vouched("Origin", "https://assets.example.com"), fiber.StatusForbidden, "")
	checkSessionIdentity(t, handler, "form of another site", vouched("Content-Type", "text/plain"), fiber.StatusUnsupportedMediaType, "")
	checkSessionIdentity(t, handler, "another secret", vouched("X-Auth-Proxy-Secret", "x"), fiber.StatusUnauthorized, "")
	checkSessionIdentity(t, handler, "no identity", vouched("X-Kratos-Identity-Id", " "), fiber.StatusUnauthorized, "")
	checkSessionIdentity(t, handler, "no proxy", map[string]string{"X-Kratos-Identity-Id": "identity", "Cookie": "ory_kratos_session=x", "Authorization": "Bearer x"}, fiber.StatusUnauthorized, "")
}

func TestVerifySessionIdentityAsksKratos(t *testing.T) {
	handler, db, kratos := newVerifiedEmailTest(t)
	handler.ConfigureTrustedBrowserOrigins("https://toolbox.example.com")
	kratos.set("newcomer", "a@example.test", false)
	checkSessionIdentity(t, handler, "session token", map[string]string{"X-Session-Token": "newcomer"}, fiber.StatusOK, "newcomer")
	if users := db.User.Query().CountX(t.Context()); users != 0 {
		t.Errorf("%d accounts, want none before the address is verified", users)
	}
	checkSessionIdentity(t, handler, "unknown session", map[string]string{"Cookie": "ory_kratos_session=x"}, fiber.StatusServiceUnavailable, "")
	checkSessionIdentity(t, handler, "nothing", nil, fiber.StatusUnauthorized, "")
	checkSessionIdentity(t, handler, "identity in the header only", map[string]string{"X-Kratos-Identity-Id": "newcomer"}, fiber.StatusUnauthorized, "")
	checkSessionIdentity(t, handler, "cookie from another site", map[string]string{"Cookie": "ory_kratos_session=x", "Origin": "https://assets.example.com"}, fiber.StatusForbidden, "")
}
