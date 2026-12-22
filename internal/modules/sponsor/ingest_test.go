package sponsor

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"entgo.io/ent"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	manualSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/sponsormanualduration"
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

// refuse makes the database refuse, as PostgreSQL does with a value it cannot
// store, every order or profile write that match selects.
func refuse(db *postgresql.Client, match func(ent.Mutation) bool) {
	db.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
			if match(m) {
				return nil, errRefused
			}
			return next.Mutate(ctx, m)
		})
	})
}

var errRefused = errors.New("refused by the database")

// syncServer serves one page of orders and one page of supporters and counts
// the query-sponsor calls.
func syncServer(t *testing.T, orders, supporters []map[string]any) (AfdianConfig, *atomic.Int32) {
	t.Helper()
	var sponsorCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		list := orders
		if r.URL.Path == afdianQuerySponsorPath {
			sponsorCalls.Add(1)
			list = supporters
		}
		out, _ := json.Marshal(map[string]any{"ec": 200, "data": map[string]any{"total_page": 1, "list": list}})
		_, _ = w.Write(out)
	}))
	t.Cleanup(server.Close)
	return NewAfdianConfig(AfdianConfigOptions{UserID: "dev", APIToken: "token", APIBaseURL: server.URL}), &sponsorCalls
}

func supporterJSON(userID, name string) map[string]any {
	return map[string]any{"user": map[string]any{"user_id": userID, "name": name}, "all_sum_amount": "5.00"}
}

func TestSyncContinuesPastEntryThatCannotBeStored(t *testing.T) {
	const badOrder = "202606200000000000000001"
	for name, match := range map[string]func(ent.Mutation) bool{
		"order": func(m ent.Mutation) bool {
			order, ok := m.(*postgresql.SponsorAfdianOrderMutation)
			if !ok {
				return false
			}
			id, _ := order.ID()
			return id == badOrder
		},
		"supporter": func(m ent.Mutation) bool {
			row, ok := m.(*postgresql.SponsorMutation)
			if !ok {
				return false
			}
			supporter, _ := row.Name()
			return supporter == "refused"
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			db := openSponsorDB(t)
			now := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
			cfg, _ := syncServer(t,
				[]map[string]any{
					orderJSON("bad", badOrder, "plan", 0, 1, now.Add(-time.Hour)),
					orderJSON("good", "202606190000000000000001", "plan", 0, 1, now.Add(-24*time.Hour)),
				},
				[]map[string]any{supporterJSON("bad", "refused"), supporterJSON("good", "stored")},
			)
			// The sponsor with the failing entry still carries the single
			// expiry from before the split; all of it is Afdian time.
			if err := db.Sponsor.Create().SetID("afdian_bad").SetAfdianUserID("bad").SetSource("afdian").
				SetPaidAt(now.Add(-time.Hour)).SetPlanExpiresAt(now.Add(30 * 24 * time.Hour)).Exec(ctx); err != nil {
				t.Fatal(err)
			}
			var active atomic.Bool
			active.Store(true)
			refuse(db, func(m ent.Mutation) bool { return active.Load() && match(m) })

			result, err := SyncAfdianSponsors(ctx, db, cfg, now, SyncOptions{Full: true})
			if !errors.Is(err, errRefused) || strings.Contains(err.Error(), badOrder) {
				t.Fatalf("err = %v, want a summary without the order number", err)
			}
			if result.Failed != 1 || result.Orders+result.Imported != 3 || result.Split != 0 {
				t.Fatalf("result = %+v", result)
			}
			good, err := db.Sponsor.Get(ctx, "afdian_good")
			if err != nil || stringPtrValue(good.Name) != "stored" || SponsorCategory(good, now) != CategoryCurrent {
				t.Fatalf("later sponsor not stored and recomputed: %+v err=%v", good, err)
			}
			if pending, err := HasUnsplitSponsors(ctx, db); err != nil || !pending {
				t.Fatalf("pending=%v err=%v: split on an incomplete history", pending, err)
			}

			// Once everything can be stored the same pass splits the row, and
			// no Afdian time became manual time.
			active.Store(false)
			result, err = SyncAfdianSponsors(ctx, db, cfg, now, SyncOptions{Full: true})
			if err != nil || result.Failed != 0 || result.Split != 1 {
				t.Fatalf("result = %+v err=%v", result, err)
			}
			if manual, err := db.SponsorManualDuration.Query().Where(manualSchema.SponsorIDEQ("afdian_bad")).Exist(ctx); err != nil || manual {
				t.Fatalf("manual entry=%v err=%v", manual, err)
			}
		})
	}
}

// Afdian text that is not valid Unicode must not cost the page or the callback
// it arrives in.
func TestAfdianInvalidTextIsReplaced(t *testing.T) {
	now := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	for name, sent := range map[string]string{
		"half a surrogate pair": `a\ud83d`,
		"cut character":         "a\xe4\xb8",
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			// The marker is replaced after encoding, which would refuse the text.
			encode := func(value any) []byte {
				out, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				return bytes.ReplaceAll(out, []byte("MARKER"), []byte(sent))
			}
			odd := orderJSON("odd", "202606200000000000000001", "plan", 0, 1, now.Add(-time.Hour))
			odd["remark"] = "MARKER"
			orders := []map[string]any{odd, orderJSON("good", "202606190000000000000001", "plan", 0, 1, now.Add(-24*time.Hour))}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				list := orders
				if r.URL.Path == afdianQuerySponsorPath {
					list = []map[string]any{supporterJSON("odd", "MARKER"), supporterJSON("good", "stored")}
				}
				_, _ = w.Write(encode(map[string]any{"ec": 200, "data": map[string]any{"total_page": 1, "list": list}}))
			}))
			defer server.Close()
			cfg := NewAfdianConfig(AfdianConfigOptions{UserID: "dev", APIToken: "token", APIBaseURL: server.URL})

			db := openSponsorDB(t)
			result, err := SyncAfdianSponsors(ctx, db, cfg, now, SyncOptions{Full: true})
			if err != nil || result.Orders != 2 || result.Imported != 2 || result.Failed != 0 {
				t.Fatalf("result = %+v err=%v", result, err)
			}
			order, err := db.SponsorAfdianOrder.Get(ctx, "202606200000000000000001")
			if err != nil || !strings.HasPrefix(order.Remark, "a\uFFFD") || !utf8.ValidString(order.Remark) {
				t.Fatalf("order = %+v err=%v", order, err)
			}
			row, err := db.Sponsor.Get(ctx, "afdian_odd")
			if err != nil || !strings.HasPrefix(stringPtrValue(row.Name), "a\uFFFD") {
				t.Fatalf("sponsor = %+v err=%v", row, err)
			}

			body := encode(map[string]any{"ec": 200, "data": map[string]any{"type": "order", "order": odd}})
			for _, apiConfigured := range []bool{false, true} {
				parsed, ok := parseAfdianCallbackBody(body, now, apiConfigured)
				if !ok || parsed.OutTradeNo != "202606200000000000000001" || !utf8.ValidString(parsed.Remark) {
					t.Fatalf("callback (api %v) = %+v ok=%v", apiConfigured, parsed, ok)
				}
			}
		})
	}
}

func TestSyncStopsWhenDatabaseDoesNotAnswer(t *testing.T) {
	now := time.Date(2026, 6, 20, 12, 0, 0, 0, time.UTC)
	for name, stop := range map[string]func(*postgresql.Client, context.CancelFunc){
		"closed":   func(db *postgresql.Client, _ context.CancelFunc) { _ = db.Close() },
		"canceled": func(_ *postgresql.Client, cancel context.CancelFunc) { cancel() },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			db := openSponsorDB(t)
			cfg, sponsorCalls := syncServer(t, []map[string]any{
				orderJSON("a", "o2", "plan", 0, 1, now),
				orderJSON("b", "o1", "plan", 0, 1, now),
			}, nil)
			var attempts atomic.Int32
			refuse(db, func(m ent.Mutation) bool {
				if _, ok := m.(*postgresql.SponsorAfdianOrderMutation); !ok {
					return false
				}
				attempts.Add(1)
				stop(db, cancel)
				return true
			})
			result, err := SyncAfdianSponsors(ctx, db, cfg, now, SyncOptions{Full: true})
			if err == nil || result.Failed != 0 || attempts.Load() != 1 || sponsorCalls.Load() != 0 {
				t.Fatalf("result=%+v err=%v attempts=%d query-sponsor calls=%d", result, err, attempts.Load(), sponsorCalls.Load())
			}
		})
	}
}
