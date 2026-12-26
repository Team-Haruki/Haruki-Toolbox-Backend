package usergamebindings

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"

	"github.com/gofiber/fiber/v3"
)

func TestBindingWritesLeaveUnsentSwitchesAlone(t *testing.T) {
	helper, db, ctx := newDefaultBindingTestHelper(t, t.Name())
	createDefaultBindingTestUser(t, db, ctx, "owner")
	suiteOn := schema.SuiteDataPrivacySettings{AllowSakura: true}
	mysekaiOn := schema.MysekaiDataPrivacySettings{AllowPublicApi: true}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "owner"); return c.Next() })
	app.Patch("/:server/:game_user_id", handleUpdateGameAccountBinding(helper))
	app.Put("/:server/:game_user_id", handleCreateGameAccountBinding(helper))

	for _, tc := range []struct {
		name, method, body string
		want               int
		suite              schema.SuiteDataPrivacySettings
		mysekai            schema.MysekaiDataPrivacySettings
		isDefault          bool
	}{
		{"set default only", http.MethodPatch, `{"isDefault":true}`, 200, suiteOn, mysekaiOn, true},
		{"unset default only", http.MethodPatch, `{"isDefault":false}`, 200, suiteOn, mysekaiOn, false},
		{"suite only", http.MethodPatch, `{"suite":{"allowResona":true}}`, 200, schema.SuiteDataPrivacySettings{AllowResona: true}, mysekaiOn, false},
		// allowLuna is a switch of an earlier version: pages from then still send it.
		{"full body with a removed switch", http.MethodPatch,
			`{"suite":{"allowPublicApi":false,"allowSakura":false,"allow8823":true,"allowResona":false,"allowLuna":false},"mysekai":{"allowPublicApi":false,"allowFixtureApi":false,"allow8823":false,"allowResona":false,"allowLuna":true},"isDefault":true,"expected":{"suite":{"allowSakura":true,"allowLuna":false},"mysekai":{"allowPublicApi":true,"allowLuna":false}}}`,
			200, schema.SuiteDataPrivacySettings{Allow8823: true}, schema.MysekaiDataPrivacySettings{}, true},
		{"null turns off", http.MethodPatch, `{"suite":null,"mysekai":null}`, 200, schema.SuiteDataPrivacySettings{}, schema.MysekaiDataPrivacySettings{}, false},
		{"null for one object", http.MethodPatch, `{"mysekai":null,"isDefault":true}`, 200, suiteOn, schema.MysekaiDataPrivacySettings{}, true},
		{"expected switches match", http.MethodPatch, `{"suite":{},"expected":{"suite":{"allowSakura":true,"allowLuna":true},"mysekai":{"allowPublicApi":true,"allowLuna":false}}}`, 200, schema.SuiteDataPrivacySettings{}, mysekaiOn, false},
		{"suite changed elsewhere", http.MethodPatch, `{"suite":{"allowSakura":true,"allow8823":true},"expected":{"suite":{"allowSakura":true,"allow8823":true}}}`, 409, suiteOn, mysekaiOn, false},
		{"mysekai changed elsewhere", http.MethodPatch, `{"isDefault":true,"expected":{"mysekai":{"allowPublicApi":false}}}`, 409, suiteOn, mysekaiOn, false},
		{"malformed expectation", http.MethodPatch, `{"isDefault":true,"expected":{"suite":"on"}}`, 400, suiteOn, mysekaiOn, false},
		{"add again with switches", http.MethodPut, `{"suite":{"allowPublicApi":true},"mysekai":{}}`, 200, schema.SuiteDataPrivacySettings{AllowPublicApi: true}, schema.MysekaiDataPrivacySettings{}, false},
		{"add again with null", http.MethodPut, `{"suite":null}`, 200, schema.SuiteDataPrivacySettings{}, mysekaiOn, false},
		{"add again without switches", http.MethodPut, `{}`, 200, suiteOn, mysekaiOn, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db.GameAccountBinding.Delete().ExecX(ctx)
			suite, mysekai := suiteOn, mysekaiOn
			db.GameAccountBinding.Create().SetUserID("owner").SetServer("jp").SetGameUserID("42").SetVerified(true).
				SetSuite(&suite).SetMysekai(&mysekai).ExecX(ctx)
			req := httptest.NewRequest(tc.method, "/jp/42", strings.NewReader(tc.body))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			if resp.StatusCode != tc.want {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.want)
			}
			row := db.GameAccountBinding.Query().Where(gameaccountbinding.GameUserIDEQ("42")).OnlyX(ctx)
			// No stored object is the same as every switch off.
			var gotSuite schema.SuiteDataPrivacySettings
			var gotMysekai schema.MysekaiDataPrivacySettings
			if row.Suite != nil {
				gotSuite = *row.Suite
			}
			if row.Mysekai != nil {
				gotMysekai = *row.Mysekai
			}
			if gotSuite != tc.suite || gotMysekai != tc.mysekai || row.IsDefault != tc.isDefault {
				t.Fatalf("suite %+v, mysekai %+v, default %v", gotSuite, gotMysekai, row.IsDefault)
			}
		})
	}
}

func TestDataGrantLastsAtMostOneYear(t *testing.T) {
	helper, db, ctx := newDefaultBindingTestHelper(t, t.Name())
	createDefaultBindingTestUser(t, db, ctx, "owner")
	createDefaultBindingTestUser(t, db, ctx, "friend")
	createDefaultBindingTestUser(t, db, ctx, "old-friend")
	createBindingViaSave(t, helper, ctx, "jp", "42", "owner")
	now := time.Now().UTC().Truncate(time.Second)
	decade := now.AddDate(10, 0, 0)
	if _, err := db.UpsertGameAccountDataGrant(ctx, "owner", "old-friend", "jp", "42", "suite", decade); err != nil {
		t.Fatal(err)
	}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "owner"); return c.Next() })
	app.Put("/:server/:game_user_id/:data_type/:grantee_user_id", handleUpsertGameAccountDataGrant(helper))
	for _, tc := range []struct {
		name, grantee string
		expiresAt     time.Time
		want          int
	}{
		{"this date next year", "friend", now.AddDate(1, 0, 0), 200},
		{"two years", "friend", now.AddDate(2, 0, 0), 400},
		{"old grant with its own expiry", "old-friend", decade, 200},
		{"old grant extended", "old-friend", decade.AddDate(0, 0, 1), 400},
		{"old grant shortened", "old-friend", now.AddDate(0, 1, 0), 200},
		{"old grant cannot return to its first expiry", "old-friend", decade, 400},
	} {
		req := httptest.NewRequest(http.MethodPut, "/jp/42/suite/"+tc.grantee, strings.NewReader(`{"expiresAt":"`+tc.expiresAt.Format(time.RFC3339)+`"}`))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s: status = %d, want %d", tc.name, resp.StatusCode, tc.want)
		}
	}
}
