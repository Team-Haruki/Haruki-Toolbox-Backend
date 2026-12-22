package sponsor

import (
	json "encoding/json/v2"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestTrimLimitKeepsTextStorable(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		max         int
		want        string
	}{
		{"fits", "  谢谢 ", 6, "谢谢"},
		{"cut inside a character", strings.Repeat("中", 334), 1000, strings.Repeat("中", 333)},
		{"cut at a character boundary", strings.Repeat("中", 4), 9, strings.Repeat("中", 3)},
		{"cut inside an emoji", "ab😀", 5, "ab"},
		{"limit below one character", "中", 2, ""},
		{"no limit", strings.Repeat("中", 334), 0, strings.Repeat("中", 334)},
		{"invalid UTF-8", "a\xe4\xb8b", 10, "a\uFFFDb"},
		{"replacement makes it too long", "\xffabc", 5, "\uFFFDab"},
		{"NUL", "\x00 a\x00b", 10, "ab"},
	} {
		got := trimLimit(tc.value, tc.max)
		if got != tc.want || !utf8.ValidString(got) {
			t.Errorf("%s: trimLimit = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestAfdianTextIsStorable(t *testing.T) {
	now := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	raw := orderJSON("user\x00", "order\x00", "plan", 0, 1, now)
	raw["remark"] = strings.Repeat("中", 400)
	raw["user_name"] = strings.Repeat("名", 43)
	raw["plan_title"] = "月\x00度"
	order := mustParseOrder(t, raw, now)
	if order.Remark != strings.Repeat("中", 333) || order.UserName != strings.Repeat("名", 42) || order.PlanTitle != "月度" {
		t.Fatalf("remark %d bytes, name %q, plan %q", len(order.Remark), order.UserName, order.PlanTitle)
	}
	if order.OutTradeNo != "order" || order.AfdianUserID != "user" {
		t.Fatalf("ids = %q, %q", order.OutTradeNo, order.AfdianUserID)
	}
	// Without its NUL this order has no number.
	if _, ok := parseAfdianOrder(orderJSON("user", "\x00", "plan", 0, 1, now), now); ok {
		t.Fatalf("an order without a number was accepted")
	}

	item, ok := parseAfdianSponsorItem(map[string]any{
		"user": map[string]any{"user_id": "user\x00", "name": "A\x00B"},
		"tags": []any{"x\x00", float64(1)},
	})
	if !ok || item.ID != stableSponsorID(order.AfdianUserID, "") || item.AfdianUserID != "user" || item.Name != "AB" {
		t.Fatalf("item = %+v ok=%v", item, ok)
	}
	stored, err := json.Marshal(item.Raw)
	if err != nil || strings.Contains(string(stored), `\u0000`) || !strings.Contains(string(stored), `"AB"`) {
		t.Fatalf("raw = %s err=%v", stored, err)
	}
}
