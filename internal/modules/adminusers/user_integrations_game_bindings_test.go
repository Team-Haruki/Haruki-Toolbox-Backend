package adminusers

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"entgo.io/ent"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	"github.com/gofiber/fiber/v3"
)

func TestManagedBindingWritesRecheckOwnershipAndInvalidateGrants(t *testing.T) {
	helper := newAdminUserTicketNotificationTestHelper(t)
	db := helper.DBManager.DB
	ctx := t.Context()
	for _, id := range []string{"owner", "other"} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").ExecX(ctx)
	}
	injected := ent.Op(0)
	db.GameAccountBinding.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			if mutation.Op().Is(injected) {
				return nil, errors.New("fixture write failure")
			}
			return next.Mutate(ctx, mutation)
		})
	})
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "actor")
		c.Locals("userRole", roleAdmin)
		return c.Next()
	})
	app.Put("/:target_user_id/:server/:game_user_id", handleUpsertUserGameAccountBinding(helper))
	app.Delete("/:target_user_id/:server/:game_user_id", handleDeleteUserGameAccountBinding(helper))
	request := func(method, path string, want int) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(`{"suite":{},"mysekai":{}}`))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		response, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != want {
			t.Fatalf("%s %s = %d, want %d", method, path, response.StatusCode, want)
		}
	}
	injected = ent.OpCreate
	request(http.MethodPut, "/owner/jp/123", http.StatusInternalServerError)
	injected = 0
	request(http.MethodPut, "/owner/jp/000123", http.StatusOK)
	if row := db.GameAccountBinding.Query().OnlyX(ctx); !row.Verified || row.GameUserID != "123" {
		t.Fatalf("binding was not normalized and verified: %+v", row)
	}
	request(http.MethodPut, "/other/jp/123", http.StatusConflict)
	request(http.MethodDelete, "/other/jp/123", http.StatusConflict)
	request(http.MethodDelete, "/owner/jp/999", http.StatusNotFound)

	if _, err := db.UpsertGameAccountDataGrant(ctx, "owner", "other", "jp", "123", "suite", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	db.GameAccountBinding.Update().Where(gameaccountbinding.GameUserIDEQ("123")).SetVerified(false).ExecX(ctx)
	injected = ent.OpUpdateOne
	request(http.MethodPut, "/owner/jp/123", http.StatusInternalServerError)
	if db.GameAccountDataGrant.Query().CountX(ctx) != 1 {
		t.Fatal("failed binding update invalidated the grant")
	}
	injected = 0
	request(http.MethodPut, "/owner/jp/123", http.StatusOK)
	if db.GameAccountDataGrant.Query().CountX(ctx) != 0 {
		t.Fatal("reverification preserved an old grant")
	}
	injected = ent.OpDeleteOne
	request(http.MethodDelete, "/owner/jp/123", http.StatusInternalServerError)
	injected = 0
	request(http.MethodDelete, "/owner/jp/123", http.StatusOK)
	if db.GameAccountBinding.Query().CountX(ctx) != 0 {
		t.Fatal("delete returned success without removing the binding")
	}
}

func TestManagedBindingWritesRejectPromotionWhileWaiting(t *testing.T) {
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			helper := newAdminUserTicketNotificationTestHelper(t)
			db := helper.DBManager.DB
			ctx := t.Context()
			db.User.Create().SetID("owner").SetName("owner").SetEmail("owner@example.test").ExecX(ctx)
			db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("42").SetUserID("owner").ExecX(ctx)
			release, err := db.LockGameAccountMutation(ctx, "jp", "42")
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			seen := make(chan struct{}, 1)
			db.User.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
				return ent.QuerierFunc(func(ctx context.Context, q ent.Query) (ent.Value, error) {
					value, err := next.Query(ctx, q)
					select {
					case seen <- struct{}{}:
					default:
					}
					return value, err
				})
			}))
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Locals("userID", "actor")
				c.Locals("userRole", roleAdmin)
				return c.Next()
			})
			app.Put("/:target_user_id/:server/:game_user_id", handleUpsertUserGameAccountBinding(helper))
			app.Delete("/:target_user_id/:server/:game_user_id", handleDeleteUserGameAccountBinding(helper))
			result := make(chan int, 1)
			go func() {
				req := httptest.NewRequest(method, "/owner/jp/42", strings.NewReader(`{}`))
				req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
				response, err := app.Test(req)
				if err != nil {
					result <- 0
					return
				}
				_ = response.Body.Close()
				result <- response.StatusCode
			}()
			select {
			case <-seen:
			case <-time.After(time.Second):
				t.Fatal("request did not reach the initial owner check")
			}
			db.User.UpdateOneID("owner").SetRole(user.RoleSuperAdmin).ExecX(ctx)
			release()
			if actual := <-result; (actual != http.StatusForbidden && actual != http.StatusNotFound) || db.GameAccountBinding.Query().OnlyX(ctx).Verified {
				t.Fatalf("delayed binding mutation after promotion returned %d", actual)
			}
		})
	}
}

// The admin's write follows the rule of the user's own page: what is left out
// stays, null turns it off. The answer shows what is stored.
func TestManagedBindingWriteLeavesUnsentSwitchesAlone(t *testing.T) {
	helper := newAdminUserTicketNotificationTestHelper(t)
	db := helper.DBManager.DB
	app := newAdminUserRoutesTestApp(t, helper, func(c fiber.Ctx) error { return c.Next() })
	for _, tc := range []struct {
		name, body                 string
		verified                   bool
		suitePublic, mysekaiPublic bool
	}{
		{"nothing sent", `{}`, true, true, true},
		{"one object replaced", `{"suite":{"allowSakura":true}}`, true, false, true},
		{"null", `{"suite":null,"mysekai":null}`, true, false, false},
		{"unverified claim taken over", `{}`, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db.GameAccountBinding.Delete().ExecX(t.Context())
			db.GameAccountBinding.Create().SetUserID("target").SetServer("jp").SetGameUserID("42").SetVerified(tc.verified).
				SetSuite(&schema.SuiteDataPrivacySettings{AllowPublicApi: true}).
				SetMysekai(&schema.MysekaiDataPrivacySettings{AllowPublicApi: true}).ExecX(t.Context())
			req := httptest.NewRequest(http.MethodPut, "/users-test/users/target/game-account-bindings/jp/42", strings.NewReader(tc.body))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			var answer struct {
				UpdatedData struct {
					Binding struct {
						Suite   *schema.SuiteDataPrivacySettings   `json:"suite"`
						Mysekai *schema.MysekaiDataPrivacySettings `json:"mysekai"`
					} `json:"binding"`
				} `json:"updatedData"`
			}
			if err := json.UnmarshalRead(resp.Body, &answer); err != nil || resp.StatusCode != http.StatusOK {
				t.Fatalf("status = %d, %v", resp.StatusCode, err)
			}
			row := db.GameAccountBinding.Query().OnlyX(t.Context())
			check := func(where string, suite *schema.SuiteDataPrivacySettings, mysekai *schema.MysekaiDataPrivacySettings) {
				t.Helper()
				if got := suite != nil && suite.AllowPublicApi; got != tc.suitePublic {
					t.Errorf("%s: suite public = %v, want %v", where, got, tc.suitePublic)
				}
				if got := mysekai != nil && mysekai.AllowPublicApi; got != tc.mysekaiPublic {
					t.Errorf("%s: mysekai public = %v, want %v", where, got, tc.mysekaiPublic)
				}
			}
			check("stored", row.Suite, row.Mysekai)
			check("answered", answer.UpdatedData.Binding.Suite, answer.UpdatedData.Binding.Mysekai)
		})
	}
}

// An account an admin adds follows the rule of the user's own page, and the
// answer names the stored flag.
func TestManagedBindingBecomesTheFirstDefault(t *testing.T) {
	helper := newAdminUserTicketNotificationTestHelper(t)
	db := helper.DBManager.DB
	app := newAdminUserRoutesTestApp(t, helper, func(c fiber.Ctx) error { return c.Next() })
	// Claimed by the user long ago, never verified.
	db.GameAccountBinding.Create().SetUserID("target").SetServer("jp").SetGameUserID("44").ExecX(t.Context())
	for _, tc := range []struct {
		name, method, gameUserID string
		want                     bool
	}{
		{"first account", http.MethodPut, "42", true},
		{"second account", http.MethodPut, "43", false},
		{"default account edited", http.MethodPut, "42", true},
		{"other account edited", http.MethodPut, "43", false},
		{"default account removed", http.MethodDelete, "42", false},
		{"other account edited without a default", http.MethodPut, "43", false},
		{"claim verified without a default", http.MethodPut, "44", true},
	} {
		req := httptest.NewRequest(tc.method, "/users-test/users/target/game-account-bindings/jp/"+tc.gameUserID, strings.NewReader(`{"suite":{"allowSakura":true}}`))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		var answer struct {
			UpdatedData struct {
				Binding struct {
					IsDefault bool `json:"isDefault"`
				} `json:"binding"`
			} `json:"updatedData"`
		}
		err = json.UnmarshalRead(resp.Body, &answer)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status = %d, %v", tc.name, resp.StatusCode, err)
		}
		stored := db.GameAccountBinding.Query().Where(gameaccountbinding.GameUserIDEQ(tc.gameUserID), gameaccountbinding.IsDefaultEQ(true)).ExistX(t.Context())
		if got := answer.UpdatedData.Binding.IsDefault; got != tc.want || stored != tc.want {
			t.Errorf("%s: answered %v, stored %v, want %v", tc.name, got, stored, tc.want)
		}
	}
}
