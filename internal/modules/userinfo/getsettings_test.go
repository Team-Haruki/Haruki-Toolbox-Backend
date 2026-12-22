package userinfo

import (
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"

	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

// An answer of 200 with null data makes a client believe that the user has no
// settings; a client acts on the status only.
func TestUserInfoFailuresKeepTheirStatus(t *testing.T) {
	db := enttest.Open(t, "sqlite3", fmt.Sprintf("file:%s?mode=memory&cache=shared&_fk=1", t.Name()))
	defer db.Close()
	db.User.Create().SetID("u-1").SetName("someone").SetEmail("u1@example.com").SaveX(context.Background())
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}}

	userID := ""
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		if userID != "" {
			c.Locals("userID", userID)
		}
		return c.Next()
	})
	app.Get("/me", handleGetMe(helper, harukiAPIHelper.UserDataBuilder{}))
	app.Get("/settings", handleGetSettings(helper, harukiAPIHelper.UserDataBuilder{}))

	check := func(name string, wantStatus int, wantBody string) {
		t.Helper()
		for _, path := range []string{"/me", "/settings"} {
			resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, path, nil))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != wantStatus || !strings.Contains(string(body), wantBody) {
				t.Errorf("%s, %s: %d %s, want %d with %s", name, path, resp.StatusCode, body, wantStatus, wantBody)
			}
		}
	}
	check("no user in the request", fiber.StatusUnauthorized, `"message":"user not authenticated"`)
	userID = "deleted"
	check("user row is gone", fiber.StatusUnauthorized, `"message":"invalid user session"`)
	userID = "u-1"
	check("user exists", fiber.StatusOK, `"name":"someone"`)
	db.Close()
	check("database is down", fiber.StatusInternalServerError, `"message":"failed to query user settings"`)
}
