package adminusers

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
)

func TestHigherRoleNeedsASecondFactor(t *testing.T) {
	type request struct{ method, path, body string }
	single := func(role string) request {
		return request{http.MethodPut, "/role/target", `{"role":"` + role + `"}`}
	}
	batch := func(role string) request {
		return request{http.MethodPost, "/batch", `{"userIds":["target"],"role":"` + role + `"}`}
	}
	for name, tc := range map[string]struct {
		request     request
		from, want  user.Role
		kinds       []string
		noIdentity  bool
		unavailable bool
		status      int
		answer      string
	}{
		"with an app":                  {single("admin"), user.RoleUser, user.RoleAdmin, []string{"totp"}, false, false, 200, ""},
		"with a key":                   {single("super_admin"), user.RoleAdmin, user.RoleSuperAdmin, []string{"webauthn"}, false, false, 200, ""},
		"with recovery codes":          {batch("admin"), user.RoleUser, user.RoleAdmin, []string{"lookup_secret"}, false, false, 200, ""},
		"only a password":              {single("admin"), user.RoleUser, user.RoleUser, nil, false, false, 409, noSecondFactorMessage},
		"only first factors":           {single("admin"), user.RoleUser, user.RoleUser, []string{"passkey", "oidc"}, false, false, 409, noSecondFactorMessage},
		"from admin to super admin":    {single("super_admin"), user.RoleAdmin, user.RoleAdmin, nil, false, false, 409, noSecondFactorMessage},
		"several at once":              {batch("admin"), user.RoleUser, user.RoleUser, nil, false, false, 200, `"code":"no_second_factor"`},
		"without an identity":          {single("admin"), user.RoleUser, user.RoleUser, nil, true, false, 409, noSecondFactorMessage},
		"nobody can tell":              {single("admin"), user.RoleUser, user.RoleUser, nil, false, true, 500, "identity provider unavailable"},
		"nobody can tell, several":     {batch("admin"), user.RoleUser, user.RoleUser, nil, false, true, 200, `"code":"operation_failed"`},
		"a lower role needs nothing":   {single("user"), user.RoleAdmin, user.RoleUser, nil, false, true, 200, ""},
		"super admin to admin as well": {batch("admin"), user.RoleSuperAdmin, user.RoleAdmin, nil, false, true, 200, ""},
	} {
		t.Run(name, func(t *testing.T) {
			helper := newAdminUserTicketNotificationTestHelper(t)
			db := helper.DBManager.DB
			db.User.Create().SetID("target").SetName("Target").SetEmail("target@example.test").SetRole(tc.from).ExecX(t.Context())
			f := &fakeIdentity{id: "identity-target", hash: "h", kinds: tc.kinds}
			if tc.unavailable {
				f.asked = func(*http.Request) int { return http.StatusServiceUnavailable }
			}
			f.serve(t, helper)
			if tc.noIdentity {
				db.User.UpdateOneID("target").ClearKratosIdentityID().ExecX(t.Context())
			}
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Locals("userID", "actor")
				c.Locals("userRole", roleSuperAdmin)
				return c.Next()
			})
			app.Put("/role/:target_user_id", handleUpdateUserRole(helper))
			app.Post("/batch", handleBatchUpdateUserRole(helper))
			status, body := sendAdminJSON(t, app, tc.request.method, tc.request.path, tc.request.body)
			if status != tc.status || !strings.Contains(body, tc.answer) {
				t.Errorf("status %d: %s", status, body)
			}
			if role := db.User.GetX(t.Context(), "target").Role; role != tc.want {
				t.Errorf("the role is %s, want %s", role, tc.want)
			}
			if tc.status == 409 {
				if row := onlySystemLog(t, helper, adminAuditActionUserRoleUpdate); row.Result != systemlog.ResultFailure || row.Metadata["reason"] != adminFailureReasonNoSecondFactor {
					t.Errorf("logged as %s, %v", row.Result, row.Metadata["reason"])
				}
			}
		})
	}
}
