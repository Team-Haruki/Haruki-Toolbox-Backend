package usersocial

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

type successfulQQCaptcha struct{}

func (successfulQQCaptcha) Verify(context.Context, string, string) (*cloudflare.TurnstileResponse, error) {
	return &cloudflare.TurnstileResponse{Success: true}, nil
}

func TestQQLinkageRequiresAnOwnedChallengeAndIsHiddenBeforeVerification(t *testing.T) {
	helper := newSocialRateLimitTestHelper(t)
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	helper.DBManager.DB = db
	ctx := t.Context()
	for _, id := range []string{"owner", "other", "unbound"} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").ExecX(ctx)
	}
	db.SocialPlatformInfo.Create().SetUserID("other").SetPlatform("qq").SetPlatformUserID("123456").SetVerified(true).ExecX(ctx)
	pending := db.SocialPlatformInfo.Create().SetUserID("owner").SetPlatform("qq").SetPlatformUserID("999999").SaveX(ctx)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", c.Get("Test-Actor"))
		return c.Next()
	})
	app.Post("/send", handleSendQQMail(helper, successfulQQCaptcha{}))
	app.Post("/verify", handleVerifyQQMail(helper))
	request := func(path, actor, payload string, want int) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Test-Actor", actor)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s returned %d, want %d", path, resp.StatusCode, want)
		}
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	// The mail transport is intentionally absent. Both inputs reach the same
	// send boundary without leaking whether the target is already linked.
	linked := request("/send", "owner", `{"qq":"123456"}`, http.StatusServiceUnavailable)
	unlinked := request("/send", "owner", `{"qq":"654321"}`, http.StatusServiceUnavailable)
	if linked != unlinked {
		t.Fatal("initial send response disclosed whether the account was linked")
	}
	request("/send", "owner", `{"qq":"invalid"}`, http.StatusBadRequest)
	request("/send", "owner", `{"qq":""}`, http.StatusBadRequest)
	request("/verify", "owner", `{"qq":"invalid","oneTimePassword":"012345"}`, http.StatusBadRequest)

	cache := helper.DBManager.Redis
	key := cache.KeyBuilder().BuildOwnedEmailVerifyKey("unbound", "654321@qq.com")
	if err := cache.Redis.Set(ctx, key, "fixture:012345", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	request("/verify", "other", `{"qq":"654321","oneTimePassword":"012345"}`, http.StatusBadRequest)
	request("/verify", "unbound", `{"qq":"654321","oneTimePassword":"012345"}`, http.StatusOK)
	id := db.SocialPlatformInfo.Query().Where(socialplatforminfo.PlatformUserIDEQ("654321")).OnlyX(ctx).UserSocialPlatformInfo
	if id != "unbound" {
		t.Fatalf("verified link belongs to %q", id)
	}
	for _, tc := range []struct {
		qq   string
		want int
	}{
		{qq: "999999", want: http.StatusOK},
		{qq: "999999", want: http.StatusOK},
		{qq: "123456", want: http.StatusConflict},
		{qq: "777777", want: http.StatusBadRequest},
	} {
		key := cache.KeyBuilder().BuildOwnedEmailVerifyKey("owner", tc.qq+"@qq.com")
		if err := cache.Redis.Set(ctx, key, "fixture:012345", time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
		request("/verify", "owner", `{"qq":"`+tc.qq+`","oneTimePassword":"012345"}`, tc.want)
		if tc.want == http.StatusOK {
			if count, err := cache.Redis.Exists(ctx, key).Result(); err != nil || count != 0 {
				t.Fatalf("successful binding left a challenge, count %d, err %v", count, err)
			}
		} else if value, err := cache.Redis.Get(ctx, key).Result(); err != nil || value != "fixture:012345" {
			t.Fatalf("status %d did not restore the original challenge, err %v", tc.want, err)
		}
	}
	if current := db.SocialPlatformInfo.GetX(ctx, pending.ID); !current.Verified || current.UserSocialPlatformInfo != "owner" {
		t.Fatal("verification did not complete the owner's existing row")
	}
	if count := db.SocialPlatformInfo.Query().CountX(ctx); count != 3 {
		t.Fatalf("verification changed the number of bindings: %d", count)
	}
}

func TestClearSocialLinkRevokesLegacyGrantsForOwnerOnly(t *testing.T) {
	helper := newSocialRateLimitTestHelper(t)
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	helper.DBManager.DB = db
	ctx := t.Context()
	for _, id := range []string{"owner", "other"} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").ExecX(ctx)
		db.AuthorizeSocialPlatformInfo.Create().SetUserID(id).SetPlatform("qq").SetPlatformUserID("123456").SetPlatformID(1).ExecX(ctx)
	}
	app := fiber.New()
	app.Delete("/", func(c fiber.Ctx) error {
		c.Locals("userID", "owner")
		return c.Next()
	}, handleClearSocialPlatform(helper))
	for _, want := range []int{http.StatusOK, http.StatusBadRequest} {
		resp, err := app.Test(httptest.NewRequest(http.MethodDelete, "/", nil))
		if err != nil {
			t.Fatal(err)
		}
		answer, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != want || want == http.StatusOK && !strings.Contains(string(answer), `"deletedGrants":1`) {
			t.Fatalf("clear returned %d %s, want %d", resp.StatusCode, answer, want)
		}
	}
	if grant := db.AuthorizeSocialPlatformInfo.Query().OnlyX(ctx); grant.UserID != "other" {
		t.Fatalf("remaining grant belongs to %q", grant.UserID)
	}
	entries := db.SystemLog.Query().Where(systemlog.ActionEQ("user.social_platform.clear")).Order(systemlog.ByID()).AllX(ctx)
	if len(entries) != 2 || entries[0].Metadata["deletedGrants"] != 1.0 || entries[1].Metadata["deletedGrants"] != 0.0 {
		t.Fatalf("log entries = %v", entries)
	}
}
