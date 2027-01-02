package usersocial

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"

	"github.com/gofiber/fiber/v3"
)

func TestQQOfMailbox(t *testing.T) {
	for address, want := range map[string]string{
		"12345@qq.com":            "12345",
		"1234567890@qq.com":       "1234567890",
		"1234@qq.com":             "", // no number is that short
		"13800138000@qq.com":      "", // a phone number names a mailbox too
		"0123456@qq.com":          "",
		"somebody@qq.com":         "",
		"123456+tag@qq.com":       "",
		"123456@vip.qq.com":       "",
		"123456@foxmail.com":      "",
		"123456@qq.com.example":   "",
		"123456@qq.com@qq.com":    "",
		"１２３４５６@qq.com":           "",
		"123456@example.test":     "",
		"":                        "",
		"@qq.com":                 "",
		" 123456@qq.com":          "",
		"123456@qq.com\n@qq.com":  "",
		"123456@example@qq.com":   "",
		"\"123456\"@qq.com":       "",
		"123456@QQ.example@q.com": "",
	} {
		if qq, ok := qqOfMailbox(address); ok != (want != "") || ok && qq != want {
			t.Errorf("%q: %q, %v, want %q", address, qq, ok, want)
		}
	}
}

func TestAccountEmailLinksItsQQNumber(t *testing.T) {
	const day = 24 * time.Hour
	type address struct {
		value    string
		verified bool
		age      time.Duration // since the confirmation; negative when nobody knows
	}
	for _, tc := range []struct {
		name string
		// traits is the address of the account in Kratos, and stored the one in
		// the Toolbox.
		traits, stored string
		addresses      []address
		linked         [2]string // platform and account the user has already
		taken          string    // the number that somebody else has
		down           bool
		want           int
		link, reason   string
	}{
		{name: "confirmed", traits: "123456@qq.com", addresses: []address{{"123456@qq.com", true, day}}, want: http.StatusOK, link: "123456", reason: "ok"},
		{name: "written in capitals", traits: "123456@QQ.com", addresses: []address{{"123456@qq.com", true, day}}, want: http.StatusOK, link: "123456", reason: "ok"},
		{name: "linked already", traits: "123456@qq.com", addresses: []address{{"123456@qq.com", true, day}}, linked: [2]string{"qq", "123456"}, want: http.StatusOK, link: "123456", reason: "ok"},
		{name: "not verified", traits: "123456@qq.com", addresses: []address{{"123456@qq.com", false, day}}, want: http.StatusBadRequest, reason: "account_email_not_usable"},
		{name: "no time", traits: "123456@qq.com", addresses: []address{{"123456@qq.com", true, -1}}, want: http.StatusBadRequest, reason: "account_email_not_usable"},
		{name: "long ago", traits: "123456@qq.com", addresses: []address{{"123456@qq.com", true, 181 * day}}, want: http.StatusBadRequest, reason: "account_email_not_usable"},
		{name: "another name of a mailbox", traits: "somebody@qq.com", addresses: []address{{"somebody@qq.com", true, day}}, want: http.StatusBadRequest, reason: "account_email_not_usable"},
		{name: "a new address that waits", traits: "somebody@example.test", stored: "123456@qq.com", addresses: []address{{"somebody@example.test", false, -1}}, want: http.StatusBadRequest, reason: "account_email_not_usable"},
		{name: "the verified one is another", traits: "123456@qq.com", addresses: []address{{"654321@qq.com", true, day}}, want: http.StatusBadRequest, reason: "account_email_not_usable"},
		{name: "taken", traits: "123456@qq.com", addresses: []address{{"123456@qq.com", true, day}}, taken: "123456", want: http.StatusConflict, reason: "social_platform_conflict"},
		{name: "another account linked", traits: "123456@qq.com", addresses: []address{{"123456@qq.com", true, day}}, linked: [2]string{"discord", "77"}, want: http.StatusBadRequest, link: "77", reason: "existing_social_link"},
		{name: "Kratos is away", down: true, want: http.StatusInternalServerError, reason: "get_account_email_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kratos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.down || r.URL.Path != "/admin/identities/identity-1" {
					w.WriteHeader(http.StatusBadGateway)
					return
				}
				var addresses []string
				for _, a := range tc.addresses {
					at := ""
					if a.age >= 0 {
						at = fmt.Sprintf(`,"verified_at":%q`, time.Now().Add(-a.age).UTC().Format(time.RFC3339Nano))
					}
					addresses = append(addresses, fmt.Sprintf(`{"value":%q,"via":"email","verified":%v,"status":"completed"%s}`, a.value, a.verified, at))
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"id":"identity-1","traits":{"email":%q},"verifiable_addresses":[%s]}`, tc.traits, strings.Join(addresses, ","))
			}))
			defer kratos.Close()
			helper := newSocialRateLimitTestHelper(t)
			helper.SessionHandler = harukiAPIHelper.NewSessionHandler(nil, "")
			helper.SessionHandler.KratosAdminURL = kratos.URL
			db := enttest.Open(t, "sqlite3", "file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared&_fk=1")
			defer db.Close()
			helper.DBManager.DB = db
			ctx := t.Context()
			stored := tc.stored
			if stored == "" {
				stored = "owner@example.test"
			}
			db.User.Create().SetID("owner").SetName("owner").SetEmail(stored).ExecX(ctx)
			db.User.Create().SetID("other").SetName("other").SetEmail("other@example.test").ExecX(ctx)
			if tc.linked[0] != "" {
				db.SocialPlatformInfo.Create().SetUserID("owner").SetPlatform(tc.linked[0]).SetPlatformUserID(tc.linked[1]).SetVerified(true).ExecX(ctx)
			}
			if tc.taken != "" {
				db.SocialPlatformInfo.Create().SetUserID("other").SetPlatform("qq").SetPlatformUserID(tc.taken).SetVerified(true).ExecX(ctx)
			}

			app := fiber.New()
			app.Post("/verify", func(c fiber.Ctx) error {
				c.Locals("userID", "owner")
				c.Locals("identityID", "identity-1")
				return c.Next()
			}, handleVerifyQQMail(helper))
			// The number in the request counts for nothing, and neither does the
			// confirmation: without a new code no number moves.
			req := httptest.NewRequest(http.MethodPost, "/verify", strings.NewReader(`{"useAccountEmail":true,"qq":"999999","oneTimePassword":"000000","confirmMove":true}`))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != tc.want || tc.want == http.StatusOK && !strings.Contains(string(body), `"userId":"123456"`) {
				t.Fatalf("%d %s, want %d", resp.StatusCode, body, tc.want)
			}
			if tc.taken != "" {
				if !strings.Contains(string(body), `"message":"QQ binding already exists","updatedData":{"code":"qq_move_needs_code","canMove":false}`) {
					t.Errorf("a taken number: %s", body)
				}
				if owner := db.SocialPlatformInfo.Query().Where(socialplatforminfo.PlatformUserIDEQ(tc.taken)).OnlyX(ctx).UserSocialPlatformInfo; owner != "other" {
					t.Errorf("the number belongs to %s now", owner)
				}
			}
			var links []string
			for _, row := range db.SocialPlatformInfo.Query().Where(socialplatforminfo.UserSocialPlatformInfoEQ("owner")).AllX(ctx) {
				links = append(links, row.PlatformUserID)
			}
			if strings.Join(links, ",") != tc.link {
				t.Errorf("linked to %v, want %q", links, tc.link)
			}
			entry := db.SystemLog.Query().Where(systemlog.ActionEQ("user.social_platform.qq.verify")).OnlyX(ctx)
			if entry.Metadata["reason"] != tc.reason || entry.Metadata["method"] != "account_email" {
				t.Errorf("log entry = %v", entry.Metadata)
			}
		})
	}
}
