package userauth

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"

	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

// The check used to write its answer, return nil and let the registration go
// on to Kratos.
func TestRegisterStopsAtATakenEmail(t *testing.T) {
	helper, redis := newRegisterOTPHelper(t)
	db := enttest.Open(t, "sqlite3", fmt.Sprintf("file:%s?mode=memory&cache=shared&_fk=1", t.Name()))
	defer db.Close()
	helper.DBManager.DB = db
	ctx := context.Background()
	db.User.Create().SetID("u-1").SetName("linked").SetEmail("linked@example.com").SetKratosIdentityID("identity-1").SaveX(ctx)
	db.User.Create().SetID("u-2").SetName("legacy").SetEmail("legacy@example.com").SaveX(ctx)

	var kratosCalls atomic.Int32
	kratos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		kratosCalls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer kratos.Close()
	helper.SessionHandler = harukiAPIHelper.NewSessionHandler(nil, "")
	helper.SessionHandler.ConfigureIdentityProvider("kratos", kratos.URL, kratos.URL, "", "", true, true, time.Second, nil)

	app := fiber.New()
	app.Post("/register", handleRegister(helper, harukiCloudflare.NewClient(harukiCloudflare.Config{Bypass: true}), harukiAPIHelper.UserDataBuilder{}))
	register := func(email string) (int, string) {
		t.Helper()
		if err := redis.SetCache(ctx, redis.KeyBuilder().BuildEmailVerifyKey(email), "123456", time.Minute); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(
			`{"name":"n","email":"`+email+`","password":"long-enough-password","oneTimePassword":"123456","challengeToken":"bypass"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(body)
	}

	if status, body := register("linked@example.com"); status != fiber.StatusBadRequest || !strings.Contains(body, "email already in use") {
		t.Errorf("taken email: %d %s", status, body)
	}
	if calls := kratosCalls.Load(); calls != 0 {
		t.Errorf("Kratos was asked %d times for a taken email", calls)
	}
	// The owner of an account from before Kratos still gets through.
	if _, body := register("legacy@example.com"); kratosCalls.Load() == 0 {
		t.Errorf("an account without an identity was refused: %s", body)
	}
	db.Close()
	before := kratosCalls.Load()
	if status, body := register("new@example.com"); status != fiber.StatusInternalServerError || !strings.Contains(body, "database error") || kratosCalls.Load() != before {
		t.Errorf("database down: %d %s, Kratos calls %d -> %d", status, body, before, kratosCalls.Load())
	}
}
