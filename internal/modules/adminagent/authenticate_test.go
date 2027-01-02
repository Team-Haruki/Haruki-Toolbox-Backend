package adminagent

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
)

// probe answers with the owner of the token, when the token is let through.
func (f *fixture) probe(headers ...string) (int, string) {
	f.Helper()
	app := fiber.New()
	app.Post("/probe", requireToken(f.helper, f.tokens), func(c fiber.Ctx) error {
		return c.SendString(c.Locals(callerLocal).(*postgresql.AdminAgentToken).UserID)
	})
	req := httptest.NewRequest(http.MethodPost, "/probe", nil)
	req.Header["Authorization"] = headers
	resp, err := app.Test(req, fiber.TestConfig{Timeout: 30 * time.Second})
	if err != nil {
		f.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode == http.StatusUnauthorized && resp.Header.Get("WWW-Authenticate") != "Bearer" {
		f.Errorf("WWW-Authenticate = %q", resp.Header.Get("WWW-Authenticate"))
	}
	return resp.StatusCode, string(body)
}

// Every request is checked anew, and no refusal tells its reason to the client.
func TestTokensThatAreRefused(t *testing.T) {
	updateOwner := func(change func(*postgresql.UserUpdateOne)) func(*fixture, *postgresql.AdminAgentToken) {
		return func(f *fixture, _ *postgresql.AdminAgentToken) {
			update := f.db.User.UpdateOneID("root")
			change(update)
			update.ExecX(f.Context())
		}
	}
	cases := map[string]struct {
		change func(*fixture, *postgresql.AdminAgentToken)
		header func(token string) []string
		reason string
		known  bool
	}{
		"no header":    {header: func(string) []string { return nil }, reason: refusedNoToken},
		"empty header": {header: func(string) []string { return []string{""} }, reason: refusedNoToken},
		"two headers":  {header: func(token string) []string { return []string{"Bearer " + token, "Bearer " + token} }, reason: refusedSeveralTokens},
		"other scheme": {header: func(token string) []string { return []string{"Basic " + token} }, reason: refusedMalformed},
		"bare token":   {header: func(token string) []string { return []string{token} }, reason: refusedMalformed},
		"no prefix":    {header: func(token string) []string { return []string{"Bearer " + token[4:]} }, reason: refusedMalformed},
		"cut off":      {header: func(token string) []string { return []string{"Bearer " + token[:20]} }, reason: refusedMalformed},
		"stored hash":  {header: func(token string) []string { return []string{"Bearer " + hashToken(token)} }, reason: refusedMalformed},
		"unknown":      {header: func(string) []string { token, _ := newToken(); return []string{"Bearer " + token} }, reason: refusedUnknown},
		"expired":      {change: func(f *fixture, _ *postgresql.AdminAgentToken) { f.now = f.now.Add(tokenLifetime) }, reason: refusedExpired, known: true},
		"revoked": {change: func(f *fixture, row *postgresql.AdminAgentToken) {
			f.admin("root", http.MethodDelete, "/tokens/"+row.ID, "")
		}, reason: refusedRevoked, known: true},
		"owner banned":  {change: updateOwner(func(u *postgresql.UserUpdateOne) { u.SetBanned(true) }), reason: refusedOwnerBanned, known: true},
		"owner demoted": {change: updateOwner(func(u *postgresql.UserUpdateOne) { u.SetRole(userSchema.RoleAdmin) }), reason: refusedOwnerRole, known: true},
		"owner an user": {change: updateOwner(func(u *postgresql.UserUpdateOne) { u.SetRole(userSchema.RoleUser) }), reason: refusedOwnerRole, known: true},
		"owner deleted": {change: func(f *fixture, _ *postgresql.AdminAgentToken) { f.db.User.DeleteOneID("root").ExecX(f.Context()) }, reason: refusedUnknown},
		"owner not in list": {change: func(f *fixture, _ *postgresql.AdminAgentToken) {
			f.tokens.config, _ = ParseConfig(Settings{Enabled: true, AllowedUserIDs: []string{"second"}})
		}, reason: refusedOwnerNotAllowed, known: true},
		"nobody in the list": {change: func(f *fixture, _ *postgresql.AdminAgentToken) { f.tokens.config = Config{} }, reason: refusedOwnerNotAllowed, known: true},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			row, token := f.token("root", ScopeTicketsRead)
			header := []string{"Bearer " + token}
			if status, body := f.probe(header...); status != http.StatusOK || body != "root" {
				t.Fatalf("a good token: %d %s", status, body)
			}
			if tc.change != nil {
				tc.change(f, row)
			}
			if tc.header != nil {
				header = tc.header(token)
			}
			for range 3 {
				if status, body := f.probe(header...); status != http.StatusUnauthorized || body != `{"error":"unauthorized"}` {
					t.Fatalf("answer = %d %s", status, body)
				}
			}
			audits := f.audits(auditTokenRefuse)
			if len(audits) != 1 || audits[0].Metadata["reason"] != tc.reason {
				t.Fatalf("audit entries = %+v, want one with %s", audits, tc.reason)
			}
			if _, via := audits[0].Metadata["viaAgent"]; via != tc.known || (audits[0].ActorUserID != nil) != tc.known {
				t.Fatalf("audit entry = %+v", audits[0])
			}
			if strings.Contains(audits[0].String(), token) {
				t.Fatal("the audit entry holds the token")
			}
		})
	}
}

func TestTokenCheckWithoutDatabase(t *testing.T) {
	f := newFixture(t)
	_, token := f.token("root", ScopeTicketsRead)
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	if status, body := f.probe("Bearer " + token); status != http.StatusServiceUnavailable || strings.Contains(body, "sql") {
		t.Fatalf("answer = %d %s", status, body)
	}
}

func TestLastUseIsNotedOnceAMinute(t *testing.T) {
	f := newFixture(t)
	row, token := f.token("root", ScopeTicketsRead)
	start := f.now
	for _, step := range []struct{ at, want time.Duration }{{0, 0}, {30 * time.Second, 0}, {time.Minute, time.Minute}, {90 * time.Second, time.Minute}} {
		f.now = start.Add(step.at)
		if status, _ := f.probe("Bearer " + token); status != http.StatusOK {
			t.Fatalf("status = %d", status)
		}
		if got := f.db.AdminAgentToken.GetX(t.Context(), row.ID).LastUsedAt; got == nil || !got.Equal(start.Add(step.want)) {
			t.Fatalf("after %s last_used_at = %v, want %s", step.at, got, start.Add(step.want))
		}
	}
}

func TestManyRefusalsOfOneTokenAreARisk(t *testing.T) {
	f := newFixture(t)
	row, token := f.token("root", ScopeTicketsRead)
	f.admin("root", http.MethodDelete, "/tokens/"+row.ID, "")
	unknown, _ := newToken()
	for range refusalRiskThreshold + 5 {
		f.probe("Bearer " + unknown)
	}
	for range refusalRiskThreshold - 1 {
		f.probe("Bearer " + token)
	}
	if n := f.db.RiskEvent.Query().CountX(t.Context()); n != 0 {
		t.Fatalf("%d risk events below the threshold", n)
	}
	for range 10 {
		f.probe("Bearer " + token)
	}
	events := f.db.RiskEvent.Query().AllX(t.Context())
	if len(events) != 1 || events[0].TargetUserID == nil || *events[0].TargetUserID != "root" || strings.Contains(events[0].String(), token) {
		t.Fatalf("risk events = %+v", events)
	}

	// Without Redis the refusals stay refusals.
	f.redis.Close()
	if status, _ := f.probe("Bearer " + token); status != http.StatusUnauthorized {
		t.Fatalf("status = %d", status)
	}
}
