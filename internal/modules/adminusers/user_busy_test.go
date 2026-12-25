package adminusers

import (
	"context"
	"encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
)

// newBusyUserTestApp serves the real routes with a target that holds its own
// reservation, as during a transfer, and with somebody else who does not.
func newBusyUserTestApp(t *testing.T) (*harukiAPIHelper.HarukiToolboxRouterHelpers, *fiber.App, *fakeKratos, func()) {
	t.Helper()
	helper := newAdminUserTicketNotificationTestHelper(t)
	kratos := newFakeKratos(t, helper)
	app := newAdminUserRoutesTestApp(t, helper, func(c fiber.Ctx) error { return c.Next() })
	seedAdminUserTicketNotificationTestUser(t, helper, "other", "Other", "other@example.test", roleUser, false, false)
	for _, id := range []string{"target", "other"} {
		helper.DBManager.DB.User.UpdateOneID(id).SetKratosIdentityID("identity-" + id).ExecX(t.Context())
	}
	release, err := helper.DBManager.DB.LockUserMutations(t.Context(), "target")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return helper, app, kratos, release
}

func shortenTargetLockWait(t *testing.T) {
	t.Helper()
	wait, least := targetLockWait, targetLockLeast
	t.Cleanup(func() { targetLockWait, targetLockLeast = wait, least })
	targetLockWait, targetLockLeast = 50*time.Millisecond, 20*time.Millisecond
}

func askAdminUserRoute[T any](t *testing.T, app *fiber.App, method, path, body string) (int, string, T) {
	t.Helper()
	req := httptest.NewRequest(method, "/users-test/users"+path, strings.NewReader(body))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	resp, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var answer struct {
		Message     string `json:"message"`
		UpdatedData T      `json:"updatedData"`
	}
	if err := json.UnmarshalRead(resp.Body, &answer); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, answer.Message, answer.UpdatedData
}

// Nothing a user does may keep an administrator from closing their account.
func TestBusyUserIsBanned(t *testing.T) {
	shortenTargetLockWait(t)
	helper, app, kratos, _ := newBusyUserTestApp(t)

	status, message, answer := askAdminUserRoute[userBanStatusResponse](t, app, http.MethodPut, "/target/ban", `{}`)
	if status != http.StatusOK || !answer.Banned || !*answer.ClearedSessions || !answer.OperationRunning ||
		message != "user banned, but an operation of the user is still running" {
		t.Fatalf("status %d, %q, %+v", status, message, answer)
	}
	if !helper.DBManager.DB.User.GetX(t.Context(), "target").Banned || kratos.sessionsEnded.Load() != 1 {
		t.Fatalf("not banned, or %d times signed out", kratos.sessionsEnded.Load())
	}
	row := onlySystemLog(t, helper, adminAuditActionUserBan)
	if string(row.Result) != "failure" || row.Metadata["reason"] != adminFailureReasonUserBusy || row.Metadata["operationRunning"] != true {
		t.Fatalf("logged as %s %v", row.Result, row.Metadata)
	}
}

// A ban that finds somebody busy is in force at once, and complete when what
// they had begun is over.
func TestBanWaitsForWhatTheUserHadBegun(t *testing.T) {
	helper, app, kratos, release := newBusyUserTestApp(t)
	answered := make(chan string, 1)
	go func() {
		_, message, _ := askAdminUserRoute[userBanStatusResponse](t, app, http.MethodPut, "/target/ban", `{}`)
		answered <- message
	}()
	for deadline := time.Now().Add(targetLockWait / 2); ; time.Sleep(5 * time.Millisecond) {
		if helper.DBManager.DB.User.GetX(t.Context(), "target").Banned && kratos.sessionsEnded.Load() == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the ban waits for the user")
		}
	}
	select {
	case message := <-answered:
		t.Fatalf("answered %q while an operation of the user was running", message)
	case <-time.After(30 * time.Millisecond):
	}
	release()
	if message := <-answered; message != "user banned" {
		t.Fatalf("answer = %q", message)
	}
	if row := onlySystemLog(t, helper, adminAuditActionUserBan); string(row.Result) != "success" {
		t.Fatalf("logged as %s %v", row.Result, row.Metadata)
	}
}

func TestBusyUserStandsInTheWayOfNobodyInABatch(t *testing.T) {
	shortenTargetLockWait(t)
	const both = `"userIds":["target","other"]`
	for _, tc := range []struct {
		path, body, action string
		busy               batchUserOperationItemResult
		done               func(*harukiAPIHelper.HarukiToolboxRouterHelpers, *fakeKratos, string) bool
	}{
		{
			"/batch-ban", `{` + both + `}`, adminAuditActionUserBatchPrefix + adminBatchActionBan,
			batchUserOperationItemResult{UserID: "target", Success: true, Code: adminBatchResultCodeBusy, Message: "user banned, but an operation of the user is still running"},
			func(h *harukiAPIHelper.HarukiToolboxRouterHelpers, kratos *fakeKratos, id string) bool {
				return h.DBManager.DB.User.GetX(t.Context(), id).Banned && kratos.sessionsEnded.Load() == 2
			},
		},
		{
			"/batch-role", `{` + both + `,"role":"admin"}`, adminAuditActionUserBatchRole,
			batchUserOperationItemResult{UserID: "target", Code: adminBatchResultCodeBusy, Message: "user change in progress"},
			func(h *harukiAPIHelper.HarukiToolboxRouterHelpers, _ *fakeKratos, id string) bool {
				return (h.DBManager.DB.User.GetX(t.Context(), id).Role == user.RoleAdmin) == (id == "other")
			},
		},
	} {
		t.Run(tc.path, func(t *testing.T) {
			helper, app, kratos, _ := newBusyUserTestApp(t)
			status, _, answer := askAdminUserRoute[batchUserOperationResponse](t, app, http.MethodPost, tc.path, tc.body)
			want := []batchUserOperationItemResult{tc.busy, {UserID: "other", Success: true}}
			if status != http.StatusOK || !slices.Equal(answer.Results, want) || answer.Failed+answer.Incomplete != 1 {
				t.Fatalf("status %d, %+v", status, answer)
			}
			if !tc.done(helper, kratos, "target") || !tc.done(helper, kratos, "other") {
				t.Fatal("the answer does not say what was done")
			}
			row := onlySystemLog(t, helper, tc.action)
			busy, _ := row.Metadata["busyUserIds"].([]any)
			if string(row.Result) != "failure" || !slices.Equal(busy, []any{"target"}) {
				t.Fatalf("logged as %s %v", row.Result, row.Metadata)
			}
		})
	}
}

// Ending sessions concerns Kratos only and waits for nothing.
func TestBusyUserIsSignedOut(t *testing.T) {
	for path, body := range map[string]string{"/target/force-logout": `{}`, "/batch-force-logout": `{"userIds":["target","other"]}`} {
		t.Run(path, func(t *testing.T) {
			helper, app, kratos, _ := newBusyUserTestApp(t)
			before := time.Now()
			if status := sendAdminUserRequest(t, app, http.MethodPost, path, body); status != http.StatusOK {
				t.Fatalf("status %d", status)
			}
			if waited := time.Since(before); waited > targetLockWait/2 || kratos.sessionsEnded.Load() == 0 {
				t.Fatalf("%d sign-outs after %s", kratos.sessionsEnded.Load(), waited)
			}
			if row := helper.DBManager.DB.SystemLog.Query().OnlyX(t.Context()); string(row.Result) != "success" {
				t.Fatalf("logged as %s %v", row.Result, row.Metadata)
			}
		})
	}
}

// Every other change needs the reservation. Without one it is not made, and the
// log shows that somebody tried.
func TestChangeOfABusyUserIsLogged(t *testing.T) {
	for _, tc := range []struct {
		method, path, body, action string
		status                     int
	}{
		{http.MethodPut, "/target/email", `{"email":"new@example.test"}`, adminAuditActionUserEmailUpdate, http.StatusServiceUnavailable},
		{http.MethodDelete, "/target/ios-upload-code", ``, adminAuditActionUserIOSCodeClear, http.StatusServiceUnavailable},
		{http.MethodPost, "/target/revoke-oauth", `{"revokeAll":true}`, adminAuditActionUserOAuthRevoke, http.StatusServiceUnavailable},
		{http.MethodPost, "/target/reset-password", `{}`, adminAuditActionUserResetPass, http.StatusInternalServerError},
		{http.MethodPut, "/target/role", `{"role":"admin"}`, adminAuditActionUserRoleUpdate, http.StatusInternalServerError},
		{http.MethodDelete, "/target/game-account-bindings/jp/42", ``, adminAuditActionUserGameBindingDelete, http.StatusInternalServerError},
	} {
		t.Run(tc.path, func(t *testing.T) {
			helper, _, _, _ := newBusyUserTestApp(t)
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Locals("userID", "actor")
				ctx, cancel := context.WithTimeout(c.Context(), 200*time.Millisecond)
				defer cancel()
				c.SetContext(ctx)
				return c.Next()
			})
			RegisterAdminUserRoutes(helper, app.Group("/users-test"), nil, harukiAPIHelper.UserDataBuilder{}, func(c fiber.Ctx) error { return c.Next() }, t.TempDir())
			if status := sendAdminUserRequest(t, app, tc.method, tc.path, tc.body); status != tc.status {
				t.Errorf("status %d, want %d", status, tc.status)
			}
			row := onlySystemLog(t, helper, tc.action)
			if string(row.Result) != "failure" || row.Metadata["reason"] != adminFailureReasonUserBusy || row.TargetID == nil || *row.TargetID != "target" {
				t.Errorf("logged as %s %v", row.Result, row.Metadata)
			}
		})
	}
}
