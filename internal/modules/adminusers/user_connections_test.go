package adminusers

import (
	json "encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig/runtimeconfigtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/connection"
	"github.com/gofiber/fiber/v3"
)

func TestAdminsSeeAndEndConnections(t *testing.T) {
	helper := newAdminUserTicketNotificationTestHelper(t)
	helper.RuntimeConfig = runtimeconfig.New(runtimeconfig.Snapshot{Connections: runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn}}, nil)
	db, ctx := helper.DBManager.DB, t.Context()
	seedAdminUserTicketNotificationTestUser(t, helper, "target", "target", "target@example.test", roleUser, false, false)
	seedAdminUserTicketNotificationTestUser(t, helper, "super", "super", "super@example.test", roleSuperAdmin, false, false)
	policy := connections.PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn}, time.Now())
	connect := func(user, number string) {
		t.Helper()
		subject := connections.Subject{Identity: connections.Identity{Platform: "qq", PlatformUserID: number}, Source: connections.SourceQQMail}
		if _, err := connections.Connect(ctx, db, policy, user, subject, connections.Everything(true, "")); err != nil {
			t.Fatal(err)
		}
	}
	connect("target", "123456789")
	connect("target", "55555")
	connect("super", "77777")
	for i, verified := range []bool{true, true, false} {
		db.GameAccountBinding.Create().SetServer("jp").SetGameUserID(fmt.Sprint(i)).SetVerified(verified).SetUserID("target").ExecX(ctx)
	}
	refused := func(what, code string, resp *http.Response) {
		t.Helper()
		var body harukiAPIHelper.GenericResponse[map[string]string]
		if err := json.UnmarshalRead(resp.Body, &body); err != nil || body.UpdatedData == nil || (*body.UpdatedData)["code"] != code {
			t.Errorf("%s: %+v %v, want the code %s", what, body.UpdatedData, err, code)
		}
	}

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "actor")
		c.Locals("userRole", roleAdmin)
		return c.Next()
	})
	app.Get("/users", handleListUsers(helper))
	app.Get("/:target_user_id/connections", handleListUserConnections(helper))
	app.Delete("/:target_user_id/connections/:connection_id", handleRevokeUserConnection(helper))
	app.Put("/:target_user_id/social", handleUpsertUserSocialPlatform(helper))
	app.Put("/:target_user_id/grants/:platform_id", handleUpsertUserAuthorizedSocialPlatform(helper))
	app.Delete("/:target_user_id/social", handleClearUserSocialPlatform(helper))
	call := func(method, path, body string, want int) *http.Response {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		if resp.StatusCode != want {
			t.Fatalf("%s %s: %d, want %d", method, path, resp.StatusCode, want)
		}
		return resp
	}
	list := func() []adminUserConnection {
		t.Helper()
		var body harukiAPIHelper.GenericResponse[adminUserConnectionsResponse]
		if err := json.UnmarshalRead(call("GET", "/target/connections", "", 200).Body, &body); err != nil || !body.UpdatedData.Enabled {
			t.Fatalf("%+v %v", body.UpdatedData, err)
		}
		return body.UpdatedData.Items
	}
	if items := list(); len(items) != 2 || items[0].PlatformUserID != "55555" || items[0].AccountCount != 2 {
		t.Fatalf("connections: %+v", items)
	}
	for query, total := range map[string]int{"123456789": 1, "77777": 0} { // an admin does not see a super admin
		var body harukiAPIHelper.GenericResponse[adminUserListResponse]
		if err := json.UnmarshalRead(call("GET", "/users?q="+query, "", 200).Body, &body); err != nil || body.UpdatedData.Total != total {
			t.Errorf("search for %s: %+v %v", query, body.UpdatedData, err)
		}
	}
	id := list()[0].ID
	if resp := call("DELETE", "/target/connections/"+id, "", 200); resp == nil || len(list()) != 1 {
		t.Error("the connection was not ended")
	}
	if entry := onlySystemLog(t, helper, adminAuditActionUserConnectionRevoke); entry.Metadata["connectionID"] != id {
		t.Errorf("the system log does not say which: %v", entry.Metadata)
	}
	refused("unknown", "connection_not_found", call("DELETE", "/target/connections/c9999", "", fiber.StatusNotFound))
	other := db.Connection.Query().Where().AllX(ctx)
	for _, row := range other {
		if row.UserID == "super" && row.RevokedAt != nil {
			t.Error("the connection of another user was ended")
		}
	}
	// Rows from before connections would open every account beside a choice.
	refused("own account", "connections_enabled", call("PUT", "/target/social", `{"platform":"qq","userId":"88888","verified":true}`, fiber.StatusConflict))
	refused("grant", "connections_enabled", call("PUT", "/target/grants/1", `{"platform":"qq","userId":"88888"}`, fiber.StatusConflict))
	inUse := helper.RuntimeConfig
	helper.RuntimeConfig = runtimeconfig.New(runtimeconfig.Snapshot{}, nil)
	call("PUT", "/target/social", `{"platform":"qq","userId":"77777","verified":true}`, fiber.StatusConflict) // verified by another user
	helper.RuntimeConfig = inUse
	call("DELETE", "/target/social", "", 200)
	if items := list(); len(items) != 0 {
		t.Errorf("left after clearing: %+v", items)
	}
}

// The older endpoints while connections are not in use: they work without the
// settings, and what they take away ends the connection that would bring it back.
func TestAdminsChangeRowsFromBeforeConnections(t *testing.T) {
	helper := newAdminUserTicketNotificationTestHelper(t)
	db, ctx := helper.DBManager.DB, t.Context()
	seedAdminUserTicketNotificationTestUser(t, helper, "target", "target", "target@example.test", roleUser, false, false)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "actor")
		c.Locals("userRole", roleAdmin)
		return c.Next()
	})
	app.Put("/:target_user_id/social", handleUpsertUserSocialPlatform(helper))
	app.Put("/:target_user_id/grants/:platform_id", handleUpsertUserAuthorizedSocialPlatform(helper))
	app.Delete("/:target_user_id/grants/:platform_id", handleDeleteUserAuthorizedSocialPlatform(helper))
	call := func(method, path, body string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != fiber.StatusOK {
			t.Errorf("%s %s: %d", method, path, resp.StatusCode)
		}
	}
	for name, settings := range runtimeconfigtest.DuringOutage(t, runtimeconfig.Snapshot{}) {
		t.Log(name)
		helper.RuntimeConfig = settings
		call("PUT", "/target/grants/1", `{"platform":"qq","userId":"88888"}`)
		call("PUT", "/target/social", `{"platform":"qq","userId":"99999","verified":true}`)
	}

	helper.RuntimeConfig = runtimeconfig.New(runtimeconfig.Snapshot{}, nil)
	policy := connections.PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn}, time.Now())
	for _, step := range []struct{ method, path, body string }{
		{"PUT", "/target/grants/1", `{"platform":"qq","userId":"66666"}`},
		{"DELETE", "/target/grants/1", ""},
		{"PUT", "/target/social", `{"platform":"qq","userId":"66666","verified":true}`},
		{"PUT", "/target/social", `{"platform":"qq","userId":"55555","verified":false}`},
	} {
		subject := connections.Subject{Identity: connections.Identity{Platform: "qq", PlatformUserID: "55555"}, Source: connections.SourceQQInput}
		if _, err := connections.Connect(ctx, db, policy, "target", subject, connections.Everything(true, "")); err != nil {
			t.Fatal(err)
		}
		db.AuthorizeSocialPlatformInfo.Delete().ExecX(ctx)
		db.SocialPlatformInfo.Delete().ExecX(ctx)
		if strings.HasSuffix(step.path, "social") {
			db.SocialPlatformInfo.Create().SetUserID("target").SetPlatform("qq").SetPlatformUserID("55555").SetVerified(true).ExecX(ctx)
		} else {
			db.AuthorizeSocialPlatformInfo.Create().SetUserID("target").SetPlatform("qq").SetPlatformUserID("55555").SetPlatformID(1).ExecX(ctx)
		}
		call(step.method, step.path, step.body)
		if n := db.Connection.Query().Where(connection.RevokedAtIsNil()).CountX(ctx); n != 0 {
			t.Errorf("%s %s %s: the connection goes on", step.method, step.path, step.body)
		}
	}
}
