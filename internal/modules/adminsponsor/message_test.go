package adminsponsor

import (
	stdjson "encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	sharedSponsor "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/sponsor"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"

	"github.com/gofiber/fiber/v3"
)

func TestAdminDecidesWhatTheWallShows(t *testing.T) {
	env := newAdminTestEnv(t, sharedSponsor.NewAfdianConfig(sharedSponsor.AfdianConfigOptions{}))
	ctx := t.Context()
	const first, newest = "谢谢，QQ 10001", "请寄到……"
	env.db.Sponsor.Create().SetID("afdian_u").SetAfdianUserID("u").SetName("u").SetMessage(newest).SetPublicMessage("").SetDurationSplitAt(time.Now()).ExecX(ctx)
	for no, remark := range map[string]string{"1": first, "2": newest} {
		env.db.SponsorAfdianOrder.Create().SetID(no).SetSponsorID("afdian_u").SetAfdianUserID("u").SetRemark(remark).SetPaidAt(time.Now()).ExecX(ctx)
	}
	for _, step := range []struct {
		name            string
		body            map[string]any
		message, public string
		changed         bool
	}{
		{"another field", map[string]any{"avatar": ""}, newest, "", false},
		{"older client sends the form back", map[string]any{"message": newest}, newest, "", false},
		{"older client with an older remark in the form", map[string]any{"message": first}, first, "", false},
		{"back to the newest", map[string]any{"message": newest}, newest, "", false},
		{"released", map[string]any{"publicMessage": newest}, newest, newest, true},
		{"released in part", map[string]any{"publicMessage": " 加油 "}, newest, "加油", true},
		{"another field afterwards", map[string]any{"planName": "x", "message": newest}, newest, "加油", false},
		{"withdrawn", map[string]any{"publicMessage": ""}, newest, "", true},
		{"older client writes a text of its own", map[string]any{"message": "首位赞助者"}, "首位赞助者", "首位赞助者", true},
		{"the text of the admin goes with it", map[string]any{"publicMessage": "老朋友"}, "老朋友", "老朋友", true},
		{"older client empties it", map[string]any{"message": ""}, "", "", true},
	} {
		body, err := stdjson.Marshal(step.body)
		if err != nil {
			t.Fatal(err)
		}
		before := env.db.SystemLog.Query().Where(systemlog.ActionEQ(adminSponsorActionUpdate)).CountX(ctx)
		got := decode[adminSponsorMutationResponse](t, env.do(t, http.MethodPut, "/api/admin/sponsors/afdian_u", "admin-1", string(body))).Sponsor
		if got.Message != step.message || got.PublicMessage != step.public {
			t.Fatalf("%s: message %q, public %q", step.name, got.Message, got.PublicMessage)
		}
		logs := env.db.SystemLog.Query().Where(systemlog.ActionEQ(adminSponsorActionUpdate)).Order(systemlog.ByID()).AllX(ctx)
		if len(logs) != before+1 || (logs[before].Metadata["public_message_changed"] == true) != step.changed {
			t.Fatalf("%s: audit = %v", step.name, logs[before:])
		}
	}
	expectStatus(t, env.do(t, http.MethodPut, "/api/admin/sponsors/afdian_u", "admin-1", `{"publicMessage":"`+strings.Repeat("中", 1001)+`"}`), fiber.StatusBadRequest)

	// Nor does saving the form release a text that nobody could attribute.
	env.db.Sponsor.Create().SetID("afdian_v").SetAfdianUserID("v").SetMessage("谁写的？").SetPublicMessage("").SetDurationSplitAt(time.Now()).ExecX(ctx)
	if got := decode[adminSponsorMutationResponse](t, env.do(t, http.MethodPut, "/api/admin/sponsors/afdian_v", "admin-1", `{"message":"谁写的？"}`)).Sponsor; got.PublicMessage != "" {
		t.Fatalf("released by saving the form: %+v", got)
	}

	created := decode[adminSponsorDetailResponse](t, env.do(t, http.MethodPost, "/api/admin/sponsors", "admin-1", `{"name":"A","message":"线下支持"}`)).Sponsor
	if created.Message != "线下支持" || created.PublicMessage != "线下支持" {
		t.Fatalf("supporter entered by hand: %+v", created)
	}
	listed := decode[adminSponsorListResponse](t, env.do(t, http.MethodGet, "/api/admin/sponsors", "admin-1", ""))
	for _, item := range listed.Items {
		if item.ID == created.ID && item.PublicMessage != "线下支持" {
			t.Fatalf("listed: %+v", item)
		}
	}
}
