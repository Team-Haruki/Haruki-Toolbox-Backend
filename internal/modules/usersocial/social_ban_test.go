package usersocial

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"

	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

// The first check of the ban is left out here, as if the request had passed it
// before the ban.
func TestSocialLinksLookAtTheBanUnderTheLock(t *testing.T) {
	helper := newSocialRateLimitTestHelper(t)
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer func() { _ = db.Close() }()
	helper.DBManager.DB = db
	db.User.Create().SetID("owner").SetName("owner").SetEmail("owner@example.test").SetBanned(true).SetBanReason("fixture reason").ExecX(t.Context())
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "owner")
		return c.Next()
	})
	app.Post("/mail", handleVerifyQQMail(helper))
	app.Post("/bot", handleVerifySocialPlatform(helper, NewBotVerifyConfig(BotVerifyConfigOptions{Token: "fixture-bot-secret"})))
	app.Delete("/", handleClearSocialPlatform(helper))
	send := func(method, path, payload string) (int, string) {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture-bot-secret")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(body)
	}
	cache := helper.DBManager.Redis
	mail := func() (int, string) {
		t.Helper()
		key := cache.KeyBuilder().BuildOwnedEmailVerifyKey("owner", "123456@qq.com")
		if err := cache.Redis.Set(t.Context(), key, "fixture:012345", time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
		return send(http.MethodPost, "/mail", `{"qq":"123456","oneTimePassword":"012345"}`)
	}
	// A user asks for the code, then sends it to the bot from their account.
	bot := func(qq string) (int, string) {
		t.Helper()
		if err := addSocialChallengeOwner(t.Context(), cache, "qq", qq, "owner", time.Now()); err != nil {
			t.Fatal(err)
		}
		challenge, err := encodeSocialVerificationChallenge(cache.KeyBuilder(), "fixture-code", "owner", "status-"+qq)
		if err != nil {
			t.Fatal(err)
		}
		if err := cache.SetCache(t.Context(), cache.KeyBuilder().BuildSocialVerificationChallengeKey("qq", qq, "owner"), challenge, time.Minute); err != nil {
			t.Fatal(err)
		}
		return send(http.MethodPost, "/bot", `{"platform":"qq","userId":"`+qq+`","oneTimePassword":"fixture-code"}`)
	}

	const told = "Your account has been banned: fixture reason"
	if status, body := mail(); status != http.StatusForbidden || !strings.Contains(body, told) {
		t.Errorf("QQ mail: %d %s", status, body)
	}
	// The bot repeats its answer in a chat.
	if status, body := bot("234567"); status != http.StatusBadRequest || strings.Contains(body, "ban") {
		t.Errorf("bot: %d %s", status, body)
	}
	if links := db.SocialPlatformInfo.Query().CountX(t.Context()); links != 0 {
		t.Fatalf("a banned user has %d social links", links)
	}
	db.SocialPlatformInfo.Create().SetUserID("owner").SetPlatform("qq").SetPlatformUserID("345678").SetVerified(true).ExecX(t.Context())
	if status, body := send(http.MethodDelete, "/", ""); status != http.StatusForbidden || !strings.Contains(body, told) {
		t.Errorf("clear: %d %s", status, body)
	}
	if links := db.SocialPlatformInfo.Query().CountX(t.Context()); links != 1 {
		t.Fatalf("%d links are left", links)
	}
	entries := db.SystemLog.Query().Where(systemlog.ActionHasPrefix("user.social_platform.")).AllX(t.Context())
	if len(entries) != 3 {
		t.Fatalf("%d audit entries", len(entries))
	}
	for _, entry := range entries {
		if entry.Metadata["reason"] != "user_banned" {
			t.Errorf("%s says %v", entry.Action, entry.Metadata["reason"])
		}
	}

	db.User.UpdateOneID("owner").SetBanned(false).ExecX(t.Context())
	for range 2 {
		if status, body := send(http.MethodDelete, "/", ""); status != http.StatusOK {
			t.Fatalf("clear without a ban: %d %s", status, body)
		}
		if status, body := bot("456789"); status != http.StatusOK {
			t.Fatalf("bot without a ban: %d %s", status, body)
		}
	}
	// A deleted user's code is an expired one too.
	db.SocialPlatformInfo.Delete().ExecX(t.Context())
	db.User.DeleteOneID("owner").ExecX(t.Context())
	if status, body := bot("567890"); status != http.StatusBadRequest {
		t.Errorf("bot for a deleted user: %d %s", status, body)
	}
}
