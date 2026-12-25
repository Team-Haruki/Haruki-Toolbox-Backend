package sponsor

import (
	"maps"
	"net/http"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
)

func orderWithRemark(userID, outTradeNo, remark string, paidAt time.Time) map[string]any {
	order := orderJSON(userID, outTradeNo, "plan", 0, 1, paidAt)
	order["remark"] = remark
	return order
}

// wall maps the names of the supporters to the texts that everybody sees.
func wall(t *testing.T, db *postgresql.Client, now time.Time) map[string]string {
	t.Helper()
	rows, err := QuerySponsors(t.Context(), db)
	if err != nil {
		t.Fatal(err)
	}
	texts := map[string]string{}
	for _, item := range BuildSponsorPageResponse(rows, now).Supporters {
		texts[item.Name] = item.Message
	}
	return texts
}

func TestOrderRemarkIsNotPublicUntilReleased(t *testing.T) {
	db, now := openSponsorDB(t), time.Now().UTC()
	const name = "供养者"
	row := recordOrder(t, db, orderWithRemark("u", "1", "QQ 10001", now.Add(-time.Hour)), now)
	if stringPtrValue(row.Message) != "QQ 10001" || row.PublicMessage == nil || wall(t, db, now)[name] != "" {
		t.Fatalf("message %v, wall %q", row.Message, wall(t, db, now)[name])
	}
	row.Update().SetPublicMessage("加油").ExecX(t.Context())
	if got := wall(t, db, now)[name]; got != "加油" {
		t.Fatalf("released text on the wall = %q", got)
	}
	// The next order is another remark, which nobody has released.
	row = recordOrder(t, db, orderWithRemark("u", "2", "地址是……", now), now)
	if got := wall(t, db, now)[name]; stringPtrValue(row.Message) != "地址是……" || got != "加油" {
		t.Fatalf("message %v, wall %q", row.Message, got)
	}
}

// Rows from before the two texts were separate. Only the complete order history
// tells a remark from what an admin wrote.
func TestTextsFromBeforeAreHiddenUnlessAnAdminWroteThem(t *testing.T) {
	db, now := openSponsorDB(t), time.Now().UTC()
	ctx := t.Context()
	const remark = "谢谢工具箱，我的 QQ 是 10001"
	orders := []map[string]any{
		orderWithRemark("remark", "1", remark, now.Add(-3*time.Hour)),
		orderWithRemark("older", "2", remark, now.Add(-3*time.Hour)),
		orderWithRemark("older", "3", "", now.Add(-2*time.Hour)),
		orderWithRemark("cut", "4", remark, now.Add(-3*time.Hour)),
		orderWithRemark("written", "5", remark, now.Add(-3*time.Hour)),
		orderWithRemark("hidden", "6", remark, now.Add(-3*time.Hour)),
		orderWithRemark("not-edited", "8", remark, now.Add(-3*time.Hour)),
	}
	seed := func(id, afdianUserID, name, message string) *postgresql.SponsorCreate {
		create := db.Sponsor.Create().SetID(id).SetName(name).SetMessage(message).SetDurationSplitAt(now)
		if afdianUserID != "" {
			create.SetAfdianUserID(afdianUserID)
		}
		return create
	}
	seed("afdian_remark", "remark", "remark", remark).ExecX(ctx)
	seed("afdian_older", "older", "older", remark).ExecX(ctx)
	seed("afdian_cut", "cut", "cut", "谢谢工具箱").ExecX(ctx)
	seed("afdian_written", "written", "written", "首位赞助者").ExecX(ctx)
	seed("afdian_not-edited", "not-edited", "not-edited", "谁写的？").ExecX(ctx)
	seed("afdian_no-order", "no-order", "no-order", "谁写的？").ExecX(ctx)
	seed("afdian_order_9", "", "no-user", "谁写的？").ExecX(ctx)
	seed("manual_1", "", "by-hand", "线下支持").ExecX(ctx)
	seed("afdian_hidden", "hidden", "hidden", "首位赞助者").SetPublicMessage("").ExecX(ctx)

	for _, id := range []string{"afdian_remark", "afdian_cut", "afdian_written", "afdian_no-order", "afdian_hidden"} {
		db.SystemLog.Create().SetAction(ActionAdminUpdate).SetTargetType("sponsor").SetTargetID(id).ExecX(ctx)
	}
	db.SystemLog.Create().SetAction(ActionAdminUpdate).SetTargetType("sponsor").SetTargetID("afdian_not-edited").SetResult("failure").ExecX(ctx)

	before := map[string]string{"remark": "", "not-edited": "", "older": "", "cut": "", "written": "", "no-order": "", "no-user": "", "by-hand": "线下支持", "hidden": ""}
	if got := wall(t, db, now); !maps.Equal(got, before) {
		t.Fatalf("wall before the order history is known = %v", got)
	}
	sync := func(orders []map[string]any, status int, opts SyncOptions) error {
		cfg := NewAfdianConfig(AfdianConfigOptions{UserID: "dev", APIToken: "token", APIBaseURL: afdianStub(t, orders, status, 200).URL})
		_, err := SyncAfdianSponsors(ctx, db, cfg, now, opts)
		return err
	}
	// Neither a pass that fails nor one that stops early proves anything.
	if err := sync(orders, http.StatusBadGateway, SyncOptions{Full: true}); err == nil {
		t.Fatal("the outage was not reported")
	}
	if err := sync(orders[4:], http.StatusOK, SyncOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := wall(t, db, now); !maps.Equal(got, before) {
		t.Fatalf("wall after incomplete passes = %v", got)
	}

	if err := sync(orders, http.StatusOK, SyncOptions{Full: true}); err != nil {
		t.Fatal(err)
	}
	after := maps.Clone(before)
	after["written"] = "首位赞助者"
	if got := wall(t, db, now); !maps.Equal(got, after) {
		t.Fatalf("wall = %v", got)
	}
	// What was decided once stays when the next remark arrives.
	recordOrder(t, db, orderWithRemark("written", "7", "新的备注", now), now)
	if err := sync(orders, http.StatusOK, SyncOptions{Full: true}); err != nil {
		t.Fatal(err)
	}
	if got := wall(t, db, now); got["written"] != "首位赞助者" {
		t.Fatalf("wall after the next order = %v", got)
	}
}
