package userprivateapi

import (
	"io"
	"net/http/httptest"
	"testing"

	"github.com/gofiber/fiber/v3"
)

func TestGameBindingLookupIgnoresBannedGrantors(t *testing.T) {
	env := newPrivateTestEnv(t, nil)
	db := env.helper.DBManager.DB
	for i, owner := range []string{"other", "banned"} {
		db.SocialPlatformInfo.Create().SetPlatform("qq").SetPlatformUserID([]string{"101", "102"}[i]).SetVerified(true).SetUserSocialPlatformInfo(owner).ExecX(t.Context())
	}
	db.GameAccountBinding.Create().SetServer("en").SetGameUserID("2001").SetVerified(true).SetUserID("other").ExecX(t.Context())
	grant := func(owner, platformUserID string, slot int) {
		db.AuthorizeSocialPlatformInfo.Create().SetUserID(owner).SetPlatform("qq").SetPlatformUserID(platformUserID).
			SetPlatformID(slot).SetAllowFastVerification(true).ExecX(t.Context())
	}
	// A banned user granted access to the QQ of owner, to one that nobody has
	// linked and to one that only they granted.
	grant("banned", "100", 1)
	grant("banned", "500", 2)
	grant("banned", "600", 3)
	grant("other", "500", 2)

	app := fiber.New()
	app.Get("/", handleGetGameBindings(env.helper))
	const ownerBinding = `{"server":"jp","gameUserId":"1001","isDefault":false,"source":"qq_mail"}`
	for _, tc := range []struct {
		name, platformUserID, body string
		status                     int
	}{
		{"owner with a banned grantor", "100", "[" + ownerBinding + "]", fiber.StatusOK},
		{"grants of a banned and another user", "500", `[{"server":"en","gameUserId":"2001","isDefault":false,"source":"legacy"}]`, fiber.StatusOK},
		{"grant of a banned user only", "600", "[]", fiber.StatusOK},
		{"banned owner", "102", `{"status":403,"message":"forbidden: account owner is banned"}`, fiber.StatusForbidden},
		{"nobody", "700", "[]", fiber.StatusOK},
	} {
		resp, err := app.Test(httptest.NewRequest(fiber.MethodGet, "/?platform=qq&platform_user_id="+tc.platformUserID, nil))
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != tc.status || string(body) != tc.body {
			t.Errorf("%s: %d %s, want %d %s", tc.name, resp.StatusCode, body, tc.status, tc.body)
		}
	}
}
