package gamedata

import (
	"context"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsonvalue"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/catalog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
)

// The write path against a REAL PostgreSQL (GAMEDATA_WRITE_TEST_PG).
//
// Everything else about the writer is unit-tested on the encode half: the SQL it
// builds, which columns it names, what it drops. None of that executes the
// statement, so the parts that only exist at runtime — the COALESCE merge
// actually preserving a column, the suite transaction reading the stored history
// back before merging it — have never run.
//
// A read bug serves a wrong response; a write bug corrupts the row and the next
// upload builds on it.
func writeTestStore(t *testing.T, cat *catalog.Catalog) (*Store, context.Context) {
	t.Helper()
	dsn := pgtest.Schema(t, "GAMEDATA_WRITE_TEST_PG")
	ctx := context.Background()
	pool, err := NewPool(ctx, PoolConfig{URL: dsn, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })

	if _, err := EnsureSchema(ctx, pool, true, cat); err != nil {
		t.Fatal(err)
	}
	return NewStore(pool, cat), ctx
}

func mustWrite(t *testing.T, s *Store, ctx context.Context, id int64, server string, data map[string]any, mode WriteMode) WriteStats {
	t.Helper()
	st, err := s.Write(ctx, id, server, data, mode, DefaultLimits())
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	return st
}

func mustValue(t *testing.T, s *Store, ctx context.Context, id int64, server, key string) (string, bool) {
	t.Helper()
	row, err := s.Fetch(ctx, id, server, nil)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	raw, ok, err := row.RawValue(key)
	if err != nil {
		t.Fatalf("value %s: %v", key, err)
	}
	return string(raw), ok
}

// `$set` is a top-level MERGE. A second upload that omits a key must not clear
// it — that is the difference between COALESCE and a plain EXCLUDED assignment,
// and getting it wrong silently deletes data on every partial upload.
func TestWriteMergePreservesOmittedColumns(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Suite())
	const id, server = int64(28808221489823746), "jp"

	mustWrite(t, s, ctx, id, server, map[string]any{
		"userCards": []any{map[string]any{"cardId": 1}},
		"userDecks": []any{map[string]any{"deckId": 9}},
	}, WriteMysekai)

	// Second upload carries only userCards.
	mustWrite(t, s, ctx, id, server, map[string]any{
		"userCards": []any{map[string]any{"cardId": 2}},
	}, WriteMysekai)

	cards, ok := mustValue(t, s, ctx, id, server, "userCards")
	if !ok || cards != `[{"cardId":2}]` {
		t.Fatalf("userCards = %s (ok=%v), want the newer value", cards, ok)
	}
	decks, ok := mustValue(t, s, ctx, id, server, "userDecks")
	if !ok {
		t.Fatal("userDecks was CLEARED by an upload that did not mention it")
	}
	if decks != `[{"deckId":9}]` {
		t.Fatalf("userDecks = %s", decks)
	}
}

// `updatedResources` is one field on MongoDB, so `$set` swaps the whole
// sub-document: a child the upload stopped carrying is gone there. Merging the
// children here made the row a union over every upload the player ever sent,
// which surfaced as PostgreSQL reporting resources MongoDB had already dropped.
func TestWriteMysekaiClearsAbsentFlattenedChildren(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Mysekai())
	const id, server = int64(28808221489823747), "jp"

	mustWrite(t, s, ctx, id, server, map[string]any{
		"policy": "public",
		"updatedResources": map[string]any{
			"userMysekaiGates": []any{map[string]any{"mysekaiGateId": 1}},
			"userMysekaiItems": []any{map[string]any{"mysekaiItemId": 7}},
		},
	}, WriteMysekai)

	// A later upload that no longer carries the gates.
	mustWrite(t, s, ctx, id, server, map[string]any{
		"updatedResources": map[string]any{
			"userMysekaiItems": []any{map[string]any{"mysekaiItemId": 8}},
		},
	}, WriteMysekai)

	if got, ok := mustValue(t, s, ctx, id, server, "updatedResources.userMysekaiGates"); ok {
		t.Fatalf("userMysekaiGates survived an upload that dropped it: %s", got)
	}
	items, ok := mustValue(t, s, ctx, id, server, "updatedResources.userMysekaiItems")
	if !ok || items != `[{"mysekaiItemId":8}]` {
		t.Fatalf("userMysekaiItems = %s (ok=%v), want the newer value", items, ok)
	}
	// The top-level field is still a `$set` merge and must survive.
	policy, ok := mustValue(t, s, ctx, id, server, "policy")
	if !ok || policy != `"public"` {
		t.Fatalf("policy = %s (ok=%v): a top-level field was cleared", policy, ok)
	}
}

func TestWriteMysekaiRejectsMergedRowAboveBudget(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Mysekai())
	const id, server = int64(42), "jp"
	written := strings.Repeat("x", 90)
	limits := DefaultLimits()
	limits.MaxRowBytes = 128
	if _, err := s.Write(ctx, id, server, map[string]any{"policy": written, "upload_time": int64(1)}, WriteMysekai, limits); err != nil {
		t.Fatal(err)
	}
	second := map[string]any{"mysekaiPhenomenaSchedules": strings.Repeat("y", 90), "upload_time": int64(2)}
	if _, err := s.Write(ctx, id, server, second, WriteMysekai, limits); !errors.Is(err, errStoredMysekaiRowTooLarge) {
		t.Fatalf("partial upload unexpectedly accepted: %v", err)
	}
	if stored, ok := mustValue(t, s, ctx, id, server, "policy"); !ok || stored != `"`+written+`"` {
		t.Fatalf("rejected write changed the retained field: %v %q", ok, stored)
	}
	if _, ok := mustValue(t, s, ctx, id, server, "mysekaiPhenomenaSchedules"); ok {
		t.Fatal("rejected write committed its new field")
	}
	if stamp, found, err := s.UploadTime(ctx, id, server); err != nil || !found || stamp != 1 {
		t.Fatalf("rejected write updated timestamp: %d %v %v", stamp, found, err)
	}
	second["policy"] = ""
	if _, err := s.Write(ctx, id, server, second, WriteMysekai, limits); err != nil {
		t.Fatalf("reducing retained size should allow the update: %v", err)
	}
}

// Each upload is far below its own limits, but the row keeps what the later ones
// do not carry.
func TestWriteSuiteRejectsRowAboveLimitOnDisk(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Suite())
	const id, server = int64(42), "jp"
	// PostgreSQL does not compress random text.
	random := rand.NewChaCha8([32]byte{7})
	text := func(size int) string {
		b := make([]byte, size*3/4)
		_, _ = random.Read(b)
		return base64.StdEncoding.EncodeToString(b)
	}
	first := text(maxStoredSuiteRowBytes * 5 / 8)
	mustWrite(t, s, ctx, id, server, map[string]any{"userCards": first, "upload_time": int64(1)}, WriteSuite)

	second := map[string]any{"userDecks": text(maxStoredSuiteRowBytes / 2), "upload_time": int64(2)}
	if _, err := s.Write(ctx, id, server, second, WriteSuite, DefaultLimits()); !errors.Is(err, errStoredSuiteRowTooLarge) {
		t.Fatalf("partial upload over the limit: %v", err)
	}
	if stored, ok := mustValue(t, s, ctx, id, server, "userCards"); !ok || stored != `"`+first+`"` {
		t.Fatalf("the refused write changed what was stored (%d bytes)", len(stored))
	}
	if _, ok := mustValue(t, s, ctx, id, server, "userDecks"); ok {
		t.Fatal("the refused write stored its new value")
	}
	if stamp, found, err := s.UploadTime(ctx, id, server); err != nil || !found || stamp != 1 {
		t.Fatalf("the refused write changed the upload time: %d %v %v", stamp, found, err)
	}

	// The size on disk counts: as text this one is larger than the limit.
	second["userDecks"] = strings.Repeat("a", 2*maxStoredSuiteRowBytes)
	mustWrite(t, s, ctx, id, server, second, WriteSuite)
	// A smaller value makes room.
	second["userCards"], second["userDecks"] = "", text(maxStoredSuiteRowBytes/2)
	mustWrite(t, s, ctx, id, server, second, WriteSuite)
}

// Migration replaces the whole row, so a re-run rebuilds it instead of leaving
// values no longer present in the source.
func TestWriteMigrateClearsAbsentColumns(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Suite())
	const id, server = int64(1), "jp"

	mustWrite(t, s, ctx, id, server, map[string]any{
		"userCards": []any{1}, "userDecks": []any{2},
	}, WriteMigrate)
	mustWrite(t, s, ctx, id, server, map[string]any{
		"userCards": []any{3},
	}, WriteMigrate)

	if _, ok := mustValue(t, s, ctx, id, server, "userDecks"); ok {
		t.Fatal("a migration re-run left a column the source no longer carries")
	}
}

// The three history keys accumulate across uploads: a client only sends the
// events it currently knows about, so replacing would erase a player's history
// the first time an old event drops off.
func TestWriteSuiteAccumulatesHistory(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Suite())
	const id, server = int64(7), "jp"

	mustWrite(t, s, ctx, id, server, map[string]any{
		"userEvents": []any{map[string]any{"eventId": 1, "eventPoint": 100}},
	}, WriteSuite)

	// A later upload mentions only event 2. Event 1 must survive.
	mustWrite(t, s, ctx, id, server, map[string]any{
		"userEvents": []any{map[string]any{"eventId": 2, "eventPoint": 5}},
	}, WriteSuite)

	raw, ok := mustValue(t, s, ctx, id, server, "userEvents")
	if !ok {
		t.Fatal("userEvents missing")
	}
	var events []map[string]any
	if err := json.Unmarshal([]byte(raw), &events); err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("history did not accumulate: %s", raw)
	}
}

// A higher eventPoint wins even when it arrives FIRST — the merge is not
// last-write-wins, and this is the path that reads the stored side back.
func TestWriteSuiteKeepsTheHigherEventPoint(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Suite())
	const id, server = int64(8), "jp"

	mustWrite(t, s, ctx, id, server, map[string]any{
		"userEvents": []any{map[string]any{"eventId": 1, "eventPoint": 2000000}},
	}, WriteSuite)
	mustWrite(t, s, ctx, id, server, map[string]any{
		"userEvents": []any{map[string]any{"eventId": 1, "eventPoint": 5}},
	}, WriteSuite)

	raw, _ := mustValue(t, s, ctx, id, server, "userEvents")
	var events []map[string]any
	if err := json.Unmarshal([]byte(raw), &events); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 {
		t.Fatalf("expected one event: %s", raw)
	}
	if p, _ := events[0]["eventPoint"].(float64); p != 2000000 {
		t.Fatalf("the lower eventPoint overwrote the higher one: %s", raw)
	}
}

// A game user id above 2^53 must survive the write/read round trip intact.
func TestWriteKeepsLargeIdentitiesExact(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Suite())
	const id, server = int64(9), "jp"
	const big = int64(28808221489823746)

	mustWrite(t, s, ctx, id, server, map[string]any{
		"userEvents": []any{map[string]any{"eventId": big, "eventPoint": 1}},
	}, WriteSuite)
	// A second write forces the stored side through decode -> merge -> encode.
	mustWrite(t, s, ctx, id, server, map[string]any{
		"userEvents": []any{map[string]any{"eventId": big, "eventPoint": 2}},
	}, WriteSuite)

	raw, _ := mustValue(t, s, ctx, id, server, "userEvents")
	if !containsSub(raw, "28808221489823746") {
		t.Fatalf("the identity lost precision through the merge: %s", raw)
	}
}

// Denied keys must not reach the database even when the statement executes.
func TestWriteNeverPersistsDeniedKeys(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Suite())
	const id, server = int64(10), "jp"

	st := mustWrite(t, s, ctx, id, server, map[string]any{
		"userCards":        []any{1},
		"userRegistration": map[string]any{"age": 24, "signature": "jwt"},
	}, WriteSuite)
	if st.DeniedDropped["userRegistration"] != 1 {
		t.Fatalf("denied drop not counted: %v", st.DeniedDropped)
	}

	row, err := s.Fetch(ctx, id, server, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := row.RawValue("userRegistration"); ok {
		t.Fatal("a denied key was persisted")
	}
	body, err := row.PrivateBody(nil)
	if err != nil {
		t.Fatal(err)
	}
	if containsSub(string(body), "signature") || containsSub(string(body), "userRegistration") {
		t.Fatalf("a denied key reached the response: %s", body)
	}
}

// The birthday-party write owns three columns and must leave the rest alone.
func TestWriteBirthdayPartyTouchesOnlyItsColumns(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Mysekai())
	const id, server = int64(11), "jp"

	mustWrite(t, s, ctx, id, server, map[string]any{
		"updatedResources": map[string]any{
			"userMysekaiPhotos":      []any{map[string]any{"id": 1}},
			"userMysekaiHarvestMaps": []any{map[string]any{"m": 1}},
		},
	}, WriteMysekai)

	mustWrite(t, s, ctx, id, server, map[string]any{
		"upload_time": int64(1758686145),
		"updatedResources": map[string]any{
			"userMysekaiHarvestMaps": []any{map[string]any{"m": 2}},
		},
	}, WriteBirthdayParty)

	harvest, ok := mustValue(t, s, ctx, id, server, "updatedResources.userMysekaiHarvestMaps")
	if !ok || harvest != `[{"m":2}]` {
		t.Fatalf("harvest map = %s (ok=%v)", harvest, ok)
	}
	photos, ok := mustValue(t, s, ctx, id, server, "updatedResources.userMysekaiPhotos")
	if !ok {
		t.Fatal("the birthday-party write CLEARED an unrelated column")
	}
	if photos != `[{"id":1}]` {
		t.Fatalf("photos = %s", photos)
	}
}

// Upsert must create the row on a first upload, not require one to exist.
func TestWriteCreatesTheRowOnFirstUpload(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Suite())
	const id, server = int64(12), "cn"
	if _, err := s.Fetch(ctx, id, server, nil); err == nil {
		t.Fatal("expected no row before the first write")
	}
	mustWrite(t, s, ctx, id, server, map[string]any{"userCards": []any{1}}, WriteSuite)
	if _, ok := mustValue(t, s, ctx, id, server, "userCards"); !ok {
		t.Fatal("the first upload did not create the row")
	}
}

// The composite primary key must keep two regions of one account apart.
func TestWriteKeepsRegionsSeparate(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Suite())
	const id = int64(13)

	mustWrite(t, s, ctx, id, "jp", map[string]any{"userCards": []any{1}}, WriteSuite)
	mustWrite(t, s, ctx, id, "tw", map[string]any{"userCards": []any{2}}, WriteSuite)

	jp, _ := mustValue(t, s, ctx, id, "jp", "userCards")
	tw, _ := mustValue(t, s, ctx, id, "tw", "userCards")
	if jp != `[1]` || tw != `[2]` {
		t.Fatalf("regions bled into each other: jp=%s tw=%s", jp, tw)
	}
}

// A v2-only Marshaler must also work through pgx's implicit JSONB codec.
func TestPoolUsesJSONv2Codec(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Suite())
	var kind, id string
	input := struct {
		ID jsonvalue.Number `json:"id"`
	}{ID: jsonvalue.Number("9007199254740993")}
	err := s.pool.QueryRow(ctx, "SELECT jsonb_typeof($1::jsonb->'id'), $1::jsonb->>'id'", input).Scan(&kind, &id)
	if err != nil {
		t.Fatal(err)
	}
	if kind != "number" || id != "9007199254740993" {
		t.Fatalf("pgx JSON codec changed number: %s %s", kind, id)
	}
}

func TestWriteSuiteRefreshesSameEvent(t *testing.T) {
	s, ctx := writeTestStore(t, catalog.Suite())
	const id = int64(81)
	for _, point := range []int{100, 200} {
		mustWrite(t, s, ctx, id, "jp", map[string]any{
			"userEvents": []any{map[string]any{"eventId": 1, "eventPoint": point, "rank": 10, "rankingRewardReceivedAt": 0}},
		}, WriteSuite)
	}
	mustWrite(t, s, ctx, id, "jp", map[string]any{
		"userEvents": []any{map[string]any{"eventId": 1, "eventPoint": 200, "rank": 12, "rankingRewardReceivedAt": 1758686145}},
	}, WriteSuite)
	raw, _ := mustValue(t, s, ctx, id, "jp", "userEvents")
	var events []struct {
		EventID  int   `json:"eventId"`
		Point    int   `json:"eventPoint"`
		Rank     int   `json:"rank"`
		Received int64 `json:"rankingRewardReceivedAt"`
	}
	if err := json.Unmarshal([]byte(raw), &events); err != nil {
		t.Fatal(err)
	}
	if len(events) != 1 || events[0].Point != 200 || events[0].Rank != 12 || events[0].Received != 1758686145 {
		t.Fatalf("stale event: %s", raw)
	}
}

// Hold writes until both uploads have reached PostgreSQL. Without serialization
// both read the same old history before blocking, and the last upsert loses one.
func TestWriteSuiteConcurrentUploadsPreserveHistory(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprint("existing=", existing), func(t *testing.T) {
			s, ctx := writeTestStore(t, catalog.Suite())
			ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			const id = int64(82)
			if existing {
				mustWrite(t, s, ctx, id, "jp", map[string]any{"userEvents": []any{map[string]any{"eventId": 0, "eventPoint": 10}}}, WriteSuite)
			}
			blocker, err := s.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer blocker.Rollback(context.Background())
			if _, err = blocker.Exec(ctx, "LOCK TABLE game_suite IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				t.Fatal(err)
			}
			var pid int
			if err = blocker.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 2)
			for _, event := range []int{1, 2} {
				go func() {
					_, err := s.Write(ctx, id, "jp", map[string]any{"userEvents": []any{map[string]any{"eventId": event, "eventPoint": 100}}}, WriteSuite, DefaultLimits())
					done <- err
				}()
			}
			for {
				var waiting int
				if err = s.pool.QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid))", pid).Scan(&waiting); err != nil {
					t.Fatal(err)
				}
				if waiting == 2 {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				case <-time.After(10 * time.Millisecond):
				}
			}
			if err = blocker.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err = <-done; err != nil {
					t.Fatal(err)
				}
			}
			raw, _ := mustValue(t, s, ctx, id, "jp", "userEvents")
			var events []map[string]any
			if err = json.Unmarshal([]byte(raw), &events); err != nil {
				t.Fatal(err)
			}
			want := 2
			if existing {
				want++
			}
			if len(events) != want {
				t.Fatalf("concurrent upload lost history: %s", raw)
			}
		})
	}
}
