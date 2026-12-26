package usergamebindings

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/gamebindings"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekaiapi"

	"github.com/gofiber/fiber/v3"
)

func (e *profileTestEnv) change(t *testing.T, method, user, uid, payload string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, "/tw/"+uid, strings.NewReader(payload))
	req.Header.Set("X-Test-User", user)
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(body)
}

// The game server may take seconds to show the code. A user who is banned
// meanwhile does not get the account, and is told what every other route tells
// them.
func TestBindingEndsWithTheBanOfItsUser(t *testing.T) {
	env := newProfileTestEnv(t, sekaiapi.Options{})
	db := env.helper.DBManager.DB
	env.app.Put("/:server/:game_user_id", usercore.CheckUserNotBanned(env.helper), handleCreateGameAccountBinding(env.helper))
	for _, uid := range []string{"123", "321"} { // another user's and nobody's
		env.upstream.set(uid, http.StatusOK, "code")
		if err := env.helper.DBManager.Redis.SetCache(t.Context(), harukiRedis.BuildGameAccountVerifyKey("grantee", "tw", uid), "code", time.Minute); err != nil {
			t.Fatal(err)
		}
		env.upstream.asked = func() {
			db.User.UpdateOneID("grantee").SetBanned(true).SetBanReason("fixture reason").ExecX(t.Context())
			// This is how a ban waits for what the user is doing.
			release, err := db.LockUserMutations(t.Context(), "grantee")
			if err != nil {
				t.Error(err)
				return
			}
			release()
		}
		before, err := gamebindings.Find(t.Context(), db, "tw", uid)
		if err != nil {
			t.Fatal(err)
		}
		status, late := env.change(t, http.MethodPut, "grantee", uid, `{}`)
		if status != http.StatusForbidden || !strings.Contains(late, "Your account has been banned: fixture reason") {
			t.Fatalf("binding %s of a user banned meanwhile: %d %s", uid, status, late)
		}
		if status, next := env.change(t, http.MethodPut, "grantee", uid, `{}`); status != http.StatusForbidden || next != late {
			t.Fatalf("the next request is told %d %s, this one was told %s", status, next, late)
		}
		after, err := gamebindings.Find(t.Context(), db, "tw", uid)
		if err != nil || bindingOwnerID(after) != bindingOwnerID(before) {
			t.Fatalf("%s belongs to %q now, err %v", uid, bindingOwnerID(after), err)
		}
		db.User.UpdateOneID("grantee").SetBanned(false).ClearBanReason().ExecX(t.Context())
	}
	entries := db.SystemLog.Query().Where(systemlog.ActionEQ("user.game_account_binding.create")).AllX(t.Context())
	if len(entries) != 2 || entries[0].Metadata["reason"] != "user_banned" || entries[1].Metadata["reason"] != "user_banned" {
		t.Fatalf("audit log: %v", entries)
	}

	// The same request of a user who may act.
	env.upstream.asked = nil
	if status, body := env.change(t, http.MethodPut, "grantee", "321", `{}`); status != http.StatusOK {
		t.Fatalf("binding: %d %s", status, body)
	}
}

// These handlers wait for a lock only. The first check of the ban is left out
// here, as if it had been passed before the ban.
func TestChangesOfOwnBindingsLookAtTheBanUnderTheLock(t *testing.T) {
	env := newProfileTestEnv(t, sekaiapi.Options{})
	db := env.helper.DBManager.DB
	env.app.Put("/:server/:game_user_id", handleCreateGameAccountBinding(env.helper))
	env.app.Patch("/:server/:game_user_id", handleUpdateGameAccountBinding(env.helper))
	env.app.Delete("/:server/:game_user_id", handleDeleteGameAccountBinding(env.helper))
	changes := []struct{ name, method, payload string }{
		{"add an account they have", http.MethodPut, `{"suite":{"allowPublicApi":true}}`},
		{"switches", http.MethodPatch, `{"suite":{"allowPublicApi":true}}`},
		{"default account", http.MethodPatch, `{"isDefault":true}`},
		{"unbind", http.MethodDelete, ``},
	}
	db.User.UpdateOneID("owner").SetBanned(true).ExecX(t.Context())
	before, err := gamebindings.Find(t.Context(), db, "tw", "123")
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range changes {
		status, body := env.change(t, change.method, "owner", "123", change.payload)
		if status != http.StatusForbidden || !strings.Contains(body, "Your account has been banned") {
			t.Errorf("%s: %d %s", change.name, status, body)
		}
		after, err := gamebindings.Find(t.Context(), db, "tw", "123")
		if err != nil || after == nil || after.IsDefault != before.IsDefault || after.Suite != nil {
			t.Fatalf("%s: stored %v, err %v", change.name, after, err)
		}
	}
	db.User.UpdateOneID("owner").SetBanned(false).ExecX(t.Context())
	for _, change := range changes {
		if status, body := env.change(t, change.method, "owner", "123", change.payload); status != http.StatusOK {
			t.Errorf("%s without a ban: %d %s", change.name, status, body)
		}
	}
}
