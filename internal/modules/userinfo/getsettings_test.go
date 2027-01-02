package userinfo

import (
	"context"
	"fmt"
	"io"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig/runtimeconfigtest"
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

	userID, sessionEmail := "", ""
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		if sessionEmail != "" {
			c.Locals("identityID", "identity")
			c.Locals("kratosSessionEmail", sessionEmail)
			c.Locals("emailVerified", sessionEmail == "u1@example.com")
		}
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
	// The address and its flag come from the same place, also while a changed
	// address waits for its confirmation and the row has the previous one.
	sessionEmail = "u1@example.com"
	check("verified address", fiber.StatusOK, `"emailInfo":{"email":"u1@example.com","verified":true}`)
	sessionEmail = "new@example.com"
	check("changed address", fiber.StatusOK, `"emailInfo":{"email":"new@example.com","verified":false}`)
	db.Close()
	check("database is down", fiber.StatusInternalServerError, `"message":"failed to query user settings"`)
}

// While the settings cannot be read, a user without connections notices nothing.
func TestMeDuringAnOutageOfTheSettings(t *testing.T) {
	db := enttest.Open(t, "sqlite3", fmt.Sprintf("file:%s?mode=memory&cache=shared&_fk=1", t.Name()))
	defer func() { _ = db.Close() }()
	db.User.Create().SetID("u-1").SetName("someone").SetEmail("u1@example.com").ExecX(t.Context())
	for name, settings := range runtimeconfigtest.DuringOutage(t, runtimeconfig.Snapshot{}) {
		helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}, RuntimeConfig: settings}
		app := fiber.New()
		app.Get("/me", func(c fiber.Ctx) error { c.Locals("userID", "u-1"); return c.Next() }, handleGetMe(helper, harukiAPIHelper.UserDataBuilder{}))
		resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/me", nil), fiber.TestConfig{Timeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != fiber.StatusOK || !strings.Contains(string(body), `"connectionsEnabled":false`) {
			t.Errorf("%s: %d %s", name, resp.StatusCode, body)
		}
	}
}

// The older link is the one that the older page shows and ends.
func TestProfileShowsTheIdentityThatUnlinkingEnds(t *testing.T) {
	db := enttest.Open(t, "sqlite3", fmt.Sprintf("file:%s?mode=memory&cache=shared&_fk=1", t.Name()))
	defer func() { _ = db.Close() }()
	ctx := t.Context()
	db.User.Create().SetID("u-1").SetName("someone").SetEmail("u1@example.com").ExecX(ctx)
	db.SocialPlatformInfo.Create().SetUserID("u-1").SetPlatform("qq").SetPlatformUserID("10001").SetVerified(true).ExecX(ctx)
	on := runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn}
	policy := connections.PolicyAt(on, time.Now())
	subject := connections.Subject{Identity: connections.Identity{Platform: "qq", PlatformUserID: "10002"}, Source: connections.SourceQQMail}
	if _, err := connections.Connect(ctx, db, policy, "u-1", subject, connections.Everything(true, "")); err != nil {
		t.Fatal(err)
	}
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db},
		RuntimeConfig: runtimeconfig.New(runtimeconfig.Snapshot{Connections: on}, nil)}
	app := fiber.New()
	app.Get("/me", func(c fiber.Ctx) error { c.Locals("userID", "u-1"); return c.Next() }, handleGetMe(helper, harukiAPIHelper.UserDataBuilder{}))
	for _, want := range []string{"10001", "10002"} {
		resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/me", nil))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		own, err := connections.VerifiedIdentity(ctx, db, "u-1")
		if err != nil || own.PlatformUserID != want || !strings.Contains(string(body), `"userId":"`+want+`"`) {
			t.Errorf("unlinking would end %v (%v), want %s, shown: %s", own, err, want, body)
		}
		if _, err := connections.Revoke(ctx, db, "u-1", own, connections.RevokedByUser, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
}
