package adminusers

import (
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"

	"github.com/gofiber/fiber/v3"
)

// newAdminUserRoutesTestApp serves the real routes to a super admin.
func newAdminUserRoutesTestApp(t *testing.T, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, requireReauth fiber.Handler) *fiber.App {
	t.Helper()
	seedAdminUserTicketNotificationTestUser(t, helper, "actor", "Actor", "actor@example.test", roleSuperAdmin, false, false)
	seedAdminUserTicketNotificationTestUser(t, helper, "target", "Target", "target@example.test", roleUser, false, false)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "actor"); return c.Next() })
	RegisterAdminUserRoutes(helper, app.Group("/users-test"), nil, harukiAPIHelper.UserDataBuilder{}, requireReauth, t.TempDir())
	return app
}

func sendAdminUserRequest(t *testing.T, app *fiber.App, method, path, body string) int {
	t.Helper()
	req := httptest.NewRequest(method, "/users-test/users"+path, strings.NewReader(body))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	resp, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func onlySystemLog(t *testing.T, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, action string) *postgresql.SystemLog {
	t.Helper()
	row, err := helper.DBManager.DB.SystemLog.Query().Where(systemlog.ActionEQ(action)).Only(t.Context())
	if err != nil {
		t.Fatalf("audit entry %s: %v", action, err)
	}
	return row
}

// Taking over an account through its recovery address, deleting it, or
// reading out its upload code needs the same proof as a password reset.
func TestSensitiveUserRoutesRequireRecentReauth(t *testing.T) {
	helper := newAdminUserTicketNotificationTestHelper(t)
	app := newAdminUserRoutesTestApp(t, helper, func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusTeapot) })
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPut, "/target/email", `{"email":"new@example.test"}`},
		{http.MethodPost, "/target/ios-upload-code/regenerate", `{}`},
		{http.MethodDelete, "/target/permanent", `{"confirmUserId":"target"}`},
		{http.MethodDelete, "/target", `{"confirmUserId":"target"}`},
		{http.MethodPost, "/target/reset-password", `{}`},
		{http.MethodPost, "/target/revoke-oauth", `{"revokeAll":true}`},
		{http.MethodPut, "/target/role", `{"role":"admin"}`},
		{http.MethodPost, "/batch-role", `{"userIds":["target"],"role":"admin"}`},
	} {
		if got := sendAdminUserRequest(t, app, tc.method, tc.path, tc.body); got != fiber.StatusTeapot {
			t.Errorf("%s %s returned %d without asking for reauthentication", tc.method, tc.path, got)
		}
	}
	if got := helper.DBManager.DB.User.GetX(t.Context(), "target").Email; got != "target@example.test" {
		t.Fatalf("email changed to %q", got)
	}
}

func TestEmailUpdateTellsThePreviousAddressAndIsAudited(t *testing.T) {
	helper, _, _ := newAdminUserIntegrationSessionHelper(t)
	helper.DBManager.DB = newAdminUserTicketNotificationTestHelper(t).DBManager.DB
	app := newAdminUserRoutesTestApp(t, helper, func(c fiber.Ctx) error { return c.Next() })
	previous := mailAffectedUser
	t.Cleanup(func() { mailAffectedUser = previous })
	var mailed []string
	mailAffectedUser = func(_ *harukiAPIHelper.HarukiToolboxRouterHelpers, userID, address string, email mailtemplate.Email) {
		mailed = append(mailed, userID+" "+address)
		if message, err := mailtemplate.Render(email); err != nil || strings.Contains(message.Text+message.HTML, "new@example.test") {
			t.Errorf("the notice cannot be sent or names the new address: %v", err)
		}
	}

	if got := sendAdminUserRequest(t, app, http.MethodPut, "/target/email", `{"email":"new@example.test"}`); got != fiber.StatusOK {
		t.Fatalf("status = %d", got)
	}
	if !slices.Equal(mailed, []string{"target target@example.test"}) {
		t.Fatalf("notices = %q, want one to the previous address", mailed)
	}
	metadata := onlySystemLog(t, helper, adminAuditActionUserEmailUpdate).Metadata
	if metadata["previousEmail"] != "target@example.test" || metadata["email"] != "new@example.test" || metadata["verified"] != false {
		t.Fatalf("audit metadata = %v", metadata)
	}

	mailed = nil
	if got := sendAdminUserRequest(t, app, http.MethodPut, "/target/email", `{"email":"new@example.test"}`); got != fiber.StatusOK || len(mailed) != 0 {
		t.Fatalf("saving the same address returned %d and mailed %q", got, mailed)
	}
}

func TestUserDetailReadIsAudited(t *testing.T) {
	helper := newAdminUserTicketNotificationTestHelper(t)
	app := newAdminUserRoutesTestApp(t, helper, func(c fiber.Ctx) error { return c.Next() })
	helper.DBManager.DB.IOSScriptCode.Create().SetUserID("target").SetUploadCode("fixture-code").ExecX(t.Context())
	if got := sendAdminUserRequest(t, app, http.MethodGet, "/target/detail", ""); got != fiber.StatusOK {
		t.Fatalf("status = %d", got)
	}
	row := onlySystemLog(t, helper, adminAuditActionUserDetailQuery)
	if row.TargetID == nil || *row.TargetID != "target" || string(row.Result) != "success" || row.Metadata["iosUploadCodeShown"] != true {
		t.Fatalf("audit = %+v", row)
	}
}

func TestBatchAuditNamesTheAffectedUsers(t *testing.T) {
	helper := newAdminUserTicketNotificationTestHelper(t)
	app := newAdminUserRoutesTestApp(t, helper, func(c fiber.Ctx) error { return c.Next() })
	for _, tc := range []struct{ path, body, action string }{
		{"/batch-unban", `{"userIds":["target","missing"]}`, adminAuditActionUserBatchPrefix + adminBatchActionUnban},
		{"/batch-role", `{"userIds":["target","missing"],"role":"admin"}`, adminAuditActionUserBatchRole},
		{"/batch-allow-cn-mysekai", `{"userIds":["target","missing"],"allowCNMysekai":true}`, adminAuditActionUserBatchAllowCN},
	} {
		if got := sendAdminUserRequest(t, app, http.MethodPost, tc.path, tc.body); got != fiber.StatusOK {
			t.Fatalf("%s returned %d", tc.path, got)
		}
		metadata := onlySystemLog(t, helper, tc.action).Metadata
		changed, _ := metadata["userIds"].([]any)
		failed, _ := metadata["failedUserIds"].([]any)
		if len(changed) != 1 || changed[0] != "target" || len(failed) != 1 || failed[0] != "missing" {
			t.Errorf("%s audit metadata = %v", tc.path, metadata)
		}
	}
}

// Without Hydra the grants of a banned user cannot be revoked. The ban itself
// holds, but neither the answer nor the log may call the action complete.
func TestBatchBanReportsLeftoverAccess(t *testing.T) {
	helper := newAdminUserTicketNotificationTestHelper(t)
	app := newAdminUserRoutesTestApp(t, helper, func(c fiber.Ctx) error { return c.Next() })
	unknown := strings.Repeat("x", 10_000)
	req := httptest.NewRequest(http.MethodPost, "/users-test/users/batch-ban", strings.NewReader(`{"userIds":["target","`+unknown+`"]}`))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	resp, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		UpdatedData batchUserOperationResponse `json:"updatedData"`
	}
	if err := json.UnmarshalRead(resp.Body, &body); err != nil {
		t.Fatal(err)
	}
	got := body.UpdatedData
	if got.Success != 1 || got.Failed != 1 || got.Incomplete != 1 || !got.Results[0].Success ||
		got.Results[0].Code != "access_cleanup_failed" || !strings.HasPrefix(got.Results[0].Message, "user banned, but failed to") {
		t.Fatalf("answer = %d %+v", resp.StatusCode, got)
	}
	if !helper.DBManager.DB.User.GetX(t.Context(), "target").Banned {
		t.Fatal("the user is not banned")
	}
	row := onlySystemLog(t, helper, adminAuditActionUserBatchPrefix+adminBatchActionBan)
	left, _ := row.Metadata["cleanupFailedUserIds"].([]any)
	failed, _ := row.Metadata["failedUserIds"].([]any)
	if string(row.Result) != "failure" || len(left) != 1 || left[0] != "target" || len(failed) != 1 || len(failed[0].(string)) > 100 {
		t.Fatalf("audit = %s %v", row.Result, row.Metadata)
	}
}
