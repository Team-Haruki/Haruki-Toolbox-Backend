package adminagent

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
)

func TestCreateTokenShowsItOnce(t *testing.T) {
	f := newFixture(t)
	resp, data := f.admin("root", http.MethodPost, "/tokens", `{"name":"  办公室 laptop ","scopes":["users:diagnose","tickets:read","tickets:read"]}`)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("status %d, Cache-Control %q", resp.StatusCode, resp.Header.Get("Cache-Control"))
	}
	token, _ := data["token"].(string)
	if !hasTokenForm(token) {
		t.Fatalf("token = %q", token)
	}
	delete(data, "token")
	id, _ := data["id"].(string)
	want := map[string]any{
		"id": id, "name": "办公室 laptop", "scopes": []any{"tickets:read", "users:diagnose"},
		"createdAt": f.now.Format(time.RFC3339), "expiresAt": f.now.AddDate(0, 0, 7).Format(time.RFC3339),
		"lastUsedAt": nil, "status": "active",
	}
	if fmt.Sprint(data) != fmt.Sprint(want) {
		t.Fatalf("item = %v\nwant   %v", data, want)
	}
	row := f.db.AdminAgentToken.GetX(t.Context(), id)
	if row.UserID != "root" || row.TokenSha256 != hashToken(token) {
		t.Fatalf("stored %+v", row)
	}

	// Nothing but the answer holds the token, not even the audit entry.
	_, list := f.admin("root", http.MethodGet, "/tokens", "")
	for name, value := range map[string]any{"list": list, "rows": f.db.AdminAgentToken.Query().AllX(t.Context()), "log": f.db.SystemLog.Query().AllX(t.Context())} {
		if content, _ := json.Marshal(value); strings.Contains(string(content), token) || strings.Contains(fmt.Sprint(value), token) {
			t.Errorf("the %s holds the token", name)
		}
	}
	audits := f.audits(auditTokenCreate)
	if len(audits) != 1 || audits[0].Result != systemlog.ResultSuccess || audits[0].ActorUserID == nil || *audits[0].ActorUserID != "root" ||
		audits[0].TargetID == nil || *audits[0].TargetID != id || audits[0].Metadata["name"] != "办公室 laptop" {
		t.Fatalf("audit entries = %+v", audits)
	}
}

func TestCreateTokenRefusesBadRequests(t *testing.T) {
	f := newFixture(t)
	bodies := []string{
		``, `[]`, `{}`, `{"name":"x"}`, `{"name":"x","scopes":[]}`, `{"name":"x","scopes":["tickets:write"]}`,
		`{"name":"x","scopes":["tickets:read","nothing"]}`, `{"name":"   ","scopes":["tickets:read"]}`,
		`{"name":"a\nb","scopes":["tickets:read"]}`, `{"name":"a\u202eb","scopes":["tickets:read"]}`,
		`{"name":"` + strings.Repeat("字", 65) + `","scopes":["tickets:read"]}`,
		// These have no tools yet.
		`{"name":"x","scopes":["tickets:reply"]}`, `{"name":"x","scopes":["requests:approve"]}`,
	}
	for _, body := range bodies {
		resp, data := f.admin("root", http.MethodPost, "/tokens", body)
		if resp.StatusCode != http.StatusBadRequest || data["code"] != codeInvalidRequest {
			t.Errorf("%s: %d %v", body, resp.StatusCode, data)
		}
	}
	if n := f.db.AdminAgentToken.Query().CountX(t.Context()); n != 0 {
		t.Fatalf("%d tokens were made", n)
	}
	if audits := f.audits(auditTokenCreate); len(audits) != len(bodies) || audits[0].Result != systemlog.ResultFailure {
		t.Fatalf("%d audit entries, want %d failures", len(audits), len(bodies))
	}
	if resp, _ := f.admin("root", http.MethodPost, "/tokens", `{"name":"`+strings.Repeat("字", 64)+`","scopes":["tickets:read"]}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("a name of 64 characters: %d", resp.StatusCode)
	}
}

func TestTwoActiveTokens(t *testing.T) {
	f := newFixture(t)
	const body = `{"name":"x","scopes":["tickets:read"]}`
	create := func(user string) (int, map[string]any) {
		resp, data := f.admin(user, http.MethodPost, "/tokens", body)
		return resp.StatusCode, data
	}
	_, first := create("root")
	if status, _ := create("root"); status != http.StatusOK {
		t.Fatalf("second token: %d", status)
	}
	if status, data := create("root"); status != http.StatusConflict || data["code"] != codeTokenLimitReached {
		t.Fatalf("third token: %d %v", status, data)
	}
	if status, _ := create("second"); status != http.StatusOK {
		t.Fatalf("the limit counts the tokens of others: %d", status)
	}
	f.admin("root", http.MethodDelete, "/tokens/"+first["id"].(string), "")
	if status, _ := create("root"); status != http.StatusOK {
		t.Fatalf("after revoking one: %d", status)
	}
	f.now = f.now.Add(tokenLifetime)
	if status, _ := create("root"); status != http.StatusOK {
		t.Fatalf("after both expired: %d", status)
	}
}

// The role may change between the checks of the route and the reservation.
func TestCreateTokenChecksTheOwnerAgain(t *testing.T) {
	for name, change := range map[string]func(*postgresql.UserUpdateOne){
		"demoted": func(u *postgresql.UserUpdateOne) { u.SetRole(userSchema.RoleAdmin) },
		"banned":  func(u *postgresql.UserUpdateOne) { u.SetBanned(true) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			update := f.db.User.UpdateOneID("root")
			change(update)
			update.ExecX(t.Context())
			if _, _, err := f.tokens.create(t.Context(), "root", "x", []string{"tickets:read"}); err != errNotAllowed {
				t.Fatalf("err = %v, want errNotAllowed", err)
			}
		})
	}
	f := newFixture(t)
	for _, user := range []string{"other", "alice", "nobody"} {
		if _, _, err := f.tokens.create(t.Context(), user, "x", []string{"tickets:read"}); err != errNotAllowed {
			t.Errorf("%s: err = %v, want errNotAllowed", user, err)
		}
	}
}

func TestListTokens(t *testing.T) {
	f := newFixture(t)
	add := func(id, user string, created time.Duration, revoked *time.Duration) {
		create := f.db.AdminAgentToken.Create().SetID(id).SetUserID(user).SetName(id).SetTokenSha256(hashToken(id)).
			SetScopes([]string{"tickets:read"}).SetCreatedAt(f.now.Add(created)).SetExpiresAt(f.now.Add(created + tokenLifetime))
		if revoked != nil {
			create.SetRevokedAt(f.now.Add(*revoked))
		}
		create.ExecX(t.Context())
	}
	const day = 24 * time.Hour
	ago := func(d time.Duration) *time.Duration { d = -d; return &d }
	add("active-old", "root", -6*day, nil)
	add("active-new", "root", -time.Hour, nil)
	add("revoked-new", "root", -time.Minute, ago(time.Second))
	add("expired-now", "root", -7*day, nil)
	add("expired-30", "root", -37*day, nil)
	add("expired-31", "root", -38*day, nil)
	add("revoked-31", "root", -32*day, ago(31*day))
	add("revoked-later", "root", -8*day, ago(time.Hour)) // an expired one can still be revoked
	add("not-mine", "second", -time.Hour, nil)

	_, data := f.admin("root", http.MethodGet, "/tokens", "")
	var got []string
	for _, item := range data["items"].([]any) {
		item := item.(map[string]any)
		got = append(got, item["id"].(string)+" "+item["status"].(string))
	}
	want := []string{"active-new active", "active-old active", "revoked-new revoked", "expired-now expired", "revoked-later revoked", "expired-30 expired"}
	if !slices.Equal(got, want) {
		t.Fatalf("items = %q\nwant    %q", got, want)
	}
	if data["maxActive"] != 2.0 || data["lifetimeDays"] != 7.0 || fmt.Sprint(data["scopes"]) != "[tickets:read users:diagnose requests:create]" {
		t.Fatalf("data = %v", data)
	}
	if _, data := f.admin("second", http.MethodGet, "/tokens", ""); len(data["items"].([]any)) != 1 {
		t.Fatalf("items of second = %v", data["items"])
	}
	f.db.AdminAgentToken.Delete().ExecX(t.Context())
	if _, data := f.admin("root", http.MethodGet, "/tokens", ""); data["items"] == nil {
		t.Fatal("items is null without tokens")
	}
}

func TestRevokeToken(t *testing.T) {
	f := newFixture(t)
	row, _ := f.token("root", ScopeTicketsRead)
	foreign, _ := f.token("second", ScopeTicketsRead)
	for _, id := range []string{foreign.ID, "missing", strings.Repeat("x", 300)} {
		resp, data := f.admin("root", http.MethodDelete, "/tokens/"+id, "")
		if resp.StatusCode != http.StatusNotFound || data["code"] != codeTokenNotFound {
			t.Errorf("%s: %d %v", id, resp.StatusCode, data)
		}
	}
	if f.db.AdminAgentToken.GetX(t.Context(), foreign.ID).RevokedAt != nil {
		t.Fatal("the token of somebody else was revoked")
	}
	for range 2 {
		resp, data := f.admin("root", http.MethodDelete, "/tokens/"+row.ID, "")
		if resp.StatusCode != http.StatusOK || data["status"] != "revoked" || data["id"] != row.ID {
			t.Fatalf("revoke: %d %v", resp.StatusCode, data)
		}
		f.now = f.now.Add(time.Minute)
	}
	if got := f.db.AdminAgentToken.GetX(t.Context(), row.ID).RevokedAt; got == nil || !got.Equal(f.now.Add(-2*time.Minute)) {
		t.Fatalf("revoked_at = %v, want the first time", got)
	}
	if audits := f.audits(auditTokenRevoke); len(audits) != 1 || *audits[0].TargetID != row.ID {
		t.Fatalf("audit entries = %+v", audits)
	}
}

// The admin pages ask for everybody, so a refusal leaves no trace.
func TestAdministratorsOutsideTheList(t *testing.T) {
	f := newFixture(t)
	f.user("plain", userSchema.RoleAdmin)
	demoted, err := ParseConfig(Settings{Enabled: true, AllowedUserIDs: []string{"root", "plain"}})
	if err != nil {
		t.Fatal(err)
	}
	f.app.Group("/named", func(c fiber.Ctx) error {
		c.Locals("userID", "plain")
		c.Locals("userRole", "admin")
		return c.Next()
	}, requireAllowed(demoted)).Get("/", handleListTokens(f.tokens))

	for _, user := range []string{"other", "plain"} {
		for _, route := range [][2]string{{http.MethodGet, "/tokens"}, {http.MethodPost, "/tokens"}, {http.MethodDelete, "/tokens/x"}} {
			resp, data := f.admin(user, route[0], route[1], `{"name":"x","scopes":["tickets:read"]}`)
			if resp.StatusCode != http.StatusForbidden || data["code"] != codeAgentNotAllowed {
				t.Errorf("%s %s as %s: %d %v", route[0], route[1], user, resp.StatusCode, data)
			}
		}
	}
	req, _ := http.NewRequest(http.MethodGet, "/named", nil)
	if resp := f.do(req); resp.StatusCode != http.StatusForbidden {
		t.Errorf("an ordinary administrator in the list: %d", resp.StatusCode)
	}
	if logs, risks := f.db.SystemLog.Query().CountX(t.Context()), f.db.RiskEvent.Query().CountX(t.Context()); logs+risks != 0 {
		t.Fatalf("%d audit entries and %d risk events", logs, risks)
	}
}
