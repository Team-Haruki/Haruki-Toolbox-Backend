package admingamebindings

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	redisManager "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
	"github.com/redis/go-redis/v9"
)

// The switches are the previous owner's consent. Moving the account must not
// publish the new owner's data under them, whichever route moved it.
func TestReassignmentStartsWithSharingOff(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	ctx := t.Context()
	for _, id := range []string{"first", "second"} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").ExecX(ctx)
	}
	redisClient := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer redisClient.Close()
	cache := &redisManager.HarukiRedisManager{Redis: redisClient}
	for i, id := range []string{"42", "43", "44"} {
		db.GameAccountBinding.Create().SetServer("jp").SetGameUserID(id).SetVerified(true).SetUserID("first").SetIsDefault(i == 0).
			SetSuite(&schema.SuiteDataPrivacySettings{AllowPublicApi: true, AllowResona: true}).
			SetMysekai(&schema.MysekaiDataPrivacySettings{AllowPublicApi: true, AllowFixtureApi: true}).
			ExecX(ctx)
		if err := cache.SetGameDataBodyCache(ctx, "jp", "suite", int64(42+i), "public-body-"+id, "body", time.Hour); err != nil {
			t.Fatal(err)
		}
	}
	previous := mailAffectedUser
	t.Cleanup(func() { mailAffectedUser = previous })
	var mailed []string
	mailAffectedUser = func(_ *api.HarukiToolboxRouterHelpers, userID, address string, email mailtemplate.Email) {
		mailed = append(mailed, userID+" "+address)
		if _, err := mailtemplate.Render(email); err != nil {
			t.Errorf("the notice cannot be sent: %v", err)
		}
	}

	helper := &api.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db, Redis: cache}}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "actor")
		c.Locals("userRole", roleAdmin)
		return c.Next()
	})
	app.Put("/single/:server/:game_user_id", handleAdminReassignGlobalGameAccountBinding(helper))
	app.Post("/batch-reassign", handleAdminBatchReassignGlobalGameAccountBindings(helper))
	app.Post("/batch-delete", handleAdminBatchDeleteGlobalGameAccountBindings(helper))
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPut, "/single/jp/42", `{"targetUserId":"second"}`},
		{http.MethodPost, "/batch-reassign", `{"items":[{"server":"jp","gameUserId":"43","targetUserId":"second"},{"server":"jp","gameUserId":"99","targetUserId":"second"}]}`},
		{http.MethodPost, "/batch-delete", `{"items":[{"server":"jp","gameUserId":"44"}]}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("%s returned %d", tc.path, resp.StatusCode)
		}
	}

	for _, id := range []string{"42", "43"} {
		row := db.GameAccountBinding.Query().Where(gameaccountbinding.GameUserIDEQ(id)).WithUser().OnlyX(ctx)
		if row.Edges.User.ID != "second" || row.Suite == nil || *row.Suite != (schema.SuiteDataPrivacySettings{}) ||
			row.Mysekai == nil || *row.Mysekai != (schema.MysekaiDataPrivacySettings{}) {
			t.Errorf("account %s: owner %s, suite %+v, mysekai %+v", id, row.Edges.User.ID, row.Suite, row.Mysekai)
		}
		// Only the first account the new owner gets becomes their default.
		if row.IsDefault != (id == "42") {
			t.Errorf("account %s: is_default = %v", id, row.IsDefault)
		}
	}
	for _, id := range []string{"42", "43", "44"} {
		if redisClient.Exists(ctx, "public-body-"+id).Val() != 0 {
			t.Errorf("the public answer for account %s stayed cached", id)
		}
	}
	if !slices.Equal(mailed, []string{"first first@example.test", "first first@example.test"}) {
		t.Errorf("notices = %q", mailed)
	}

	for action, want := range map[string]map[string]any{
		adminAuditActionGameAccountGlobalBatchReassign: {"server": "jp", "gameUserID": "43", "sourceUserID": "first", "targetUserID": "second"},
		adminAuditActionGameAccountGlobalBatchDelete:   {"server": "jp", "gameUserID": "44", "sourceUserID": "first"},
	} {
		bindings, _ := db.SystemLog.Query().Where(systemlog.ActionEQ(action)).OnlyX(ctx).Metadata["bindings"].([]any)
		if len(bindings) != 1 {
			t.Fatalf("%s audit names %d accounts, want the changed one", action, len(bindings))
		}
		got, _ := bindings[0].(map[string]any)
		for key, value := range want {
			if got[key] != value {
				t.Errorf("%s audit %s = %v, want %v", action, key, got[key], value)
			}
		}
	}
}
