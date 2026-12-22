package gamedata

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/catalog"
)

// enumeratedColumns is a compact value whose columns all have a dictionary.
func enumeratedColumns(columns int) []byte {
	var dictionaries, values strings.Builder
	for i := range columns {
		if i > 0 {
			dictionaries.WriteByte(',')
			values.WriteByte(',')
		}
		fmt.Fprintf(&dictionaries, `"c%06d":["v%d"]`, i, i)
		fmt.Fprintf(&values, `"c%06d":[0]`, i)
	}
	return []byte(`{"__ENUM__":{` + dictionaries.String() + `},` + values.String() + `}`)
}

// Looking every column up by scanning the table took more than 100 times as long
// as parsing the value; now the whole expansion takes about twice as long. Both
// sides are slowed down alike by a busy machine or the race detector, and the
// best of a few runs counts.
func TestCompactExpansionTimeGrowsWithTheInputOnly(t *testing.T) {
	const columns = 32_000
	raw := enumeratedColumns(columns)
	timed := func(run func() error) time.Duration {
		start := time.Now()
		if err := run(); err != nil {
			t.Fatal(err)
		}
		return time.Since(start)
	}
	parsing, expanding := time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)
	for range 3 {
		parsing = min(parsing, timed(func() error {
			_, err := parseOrderedInput(t.Context(), raw, raw)
			return err
		}))
		expanding = min(expanding, timed(func() error {
			out, err := expandCompactJSONWithLimit(t.Context(), raw, 64<<20, columns)
			if err == nil && (!strings.HasPrefix(string(out), `[{"c000000":"v0","c000001":"v1",`) || !strings.HasSuffix(string(out), `"c031999":"v31999"}]`)) {
				err = fmt.Errorf("wrong values: %.80s", out)
			}
			return err
		}))
		if expanding < parsing*10 {
			return
		}
	}
	t.Fatalf("expanding %d columns took %s, parsing them %s", columns, expanding, parsing)
}

func TestCompactColumnLimit(t *testing.T) {
	limit := DefaultLimits().MaxCompactColumns
	if _, err := ExpandCompactJSON(enumeratedColumns(limit)); err != nil {
		t.Fatalf("refused at the limit: %v", err)
	}
	_, err := ExpandCompactJSON(enumeratedColumns(limit + 1))
	if refused, ok := errors.AsType[*ColumnLimitError](err); !ok || refused.Columns != limit+1 || refused.Limit != limit || !errors.Is(err, ErrPublishedResponseTooLarge) {
		t.Fatalf("err = %v", err)
	}
	// Neither spelling of the enum table counts as a column.
	for raw, refused := range map[string]bool{
		`{"a":[1],"b":[2]}`:                            false,
		`{"a":[1],"b":[2],"c":[3]}`:                    true,
		`{"__ENUM__":{"a":["x"]},"a":[0],"b":[2]}`:     false,
		`{"enums":{"a":["x"]},"a":[0],"b":[2]}`:        false,
		`{"enums":[1],"a":[0],"b":[2]}`:                true,
		`{"__ENUM__":{},"a":[0],"b":[2],"enums":[{}]}`: true,
	} {
		if _, err := expandCompactJSONWithLimit(t.Context(), []byte(raw), 1<<10, 2); (err != nil) != refused {
			t.Errorf("%s: %v", raw, err)
		}
	}
}

func compactFixture(t *testing.T) (*Store, catalog.Entry) {
	t.Helper()
	store := NewStore(nil, catalog.Suite())
	for _, entry := range store.cat.Entries {
		if entry.Storage == catalog.StorageCompactJSON {
			return store, entry
		}
	}
	t.Fatal("the catalog has no compact column")
	return nil, catalog.Entry{}
}

// ★ An upload with a value nobody could read back is refused, and a value that
// is stored already costs a reader the look, not the expansion.
func TestCompactColumnLimitAppliesToWritesAndReads(t *testing.T) {
	store, entry := compactFixture(t)
	service := &Service{suite: store, mysekai: NewStore(nil, catalog.Mysekai())}
	limits := DefaultLimits()
	limits.MaxCompactColumns = 2
	service.SetLimits(limits)
	upload := func(columns ...string) map[string]any {
		value := map[string]any{}
		for _, column := range columns {
			value[column] = []any{int64(1)}
		}
		return map[string]any{entry.Key: value}
	}
	if _, err := store.EncodeOnly(upload("a", "b"), WriteSuite, service.Limits()); err != nil {
		t.Fatal(err)
	}
	_, err := store.EncodeOnly(upload("a", "b", "c"), WriteSuite, service.Limits())
	if refused, ok := errors.AsType[*ColumnLimitError](err); !ok || refused.Columns != 3 {
		t.Fatalf("write: %v", err)
	}

	row := &Row{ctx: t.Context(), maxCompactColumns: store.maxCompactColumns, cat: store.cat, byColumn: map[string][]byte{entry.Column: []byte(`{"a":[1],"b":[2],"c":[3]}`)}}
	if !row.HasAny([]string{entry.Key}) {
		t.Fatal("a value over the limit reads as missing, which answers 404")
	}
	if _, err := row.SuiteBody([]string{entry.Key}, false); !errors.Is(err, ErrPublishedResponseTooLarge) {
		t.Fatalf("read: %v", err)
	}
	row = &Row{ctx: t.Context(), maxCompactColumns: store.maxCompactColumns, cat: store.cat, byColumn: map[string][]byte{entry.Column: []byte(`{"a":[1],"b":[2]}`)}}
	if body, err := row.SuiteBody([]string{entry.Key}, false); err != nil || string(body) != `{"`+entry.Key+`":[{"a":1,"b":2}]}` {
		t.Fatalf("read: %s, %v", body, err)
	}
}

func TestCompactExpansionEndsWithTheContext(t *testing.T) {
	store, entry := compactFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	raw := []byte(`{"a":[1,2],"b":[2,3]}`)

	row := &Row{ctx: ctx, cat: store.cat, byColumn: map[string][]byte{entry.Column: raw}}
	if _, err := row.SuiteBody([]string{entry.Key}, false); !errors.Is(err, context.Canceled) || !row.HasAny([]string{entry.Key}) {
		t.Fatalf("read: %v", err)
	}
	enc := &encoded{columns: map[string][]byte{entry.Column: raw}}
	if _, err := store.compactExpansionBytes(ctx, enc, DefaultLimits()); !errors.Is(err, context.Canceled) {
		t.Fatalf("write: %v", err)
	}
	if _, err := store.compactExpansionBytes(t.Context(), enc, DefaultLimits()); err != nil {
		t.Fatal(err)
	}
	// A row built without a context, as tools do, still expands.
	row = &Row{cat: store.cat, byColumn: map[string][]byte{entry.Column: raw}}
	if _, err := row.SuiteBody([]string{entry.Key}, false); err != nil {
		t.Fatal(err)
	}

	// Long columns are left in the middle, while parsing and while rendering.
	long := []byte(`{"a":[` + strings.TrimSuffix(strings.Repeat("1,", 1<<20), ",") + `]}`)
	countdown := &countdownContext{Context: t.Context(), left: 3}
	if _, err := expandCompactJSONWithLimit(countdown, long, 64<<20, 0); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("parsing went on: %v", err)
	}
	countdown = &countdownContext{Context: t.Context(), left: 2 + (1<<20)/contextCheckInterval}
	if _, err := expandCompactJSONWithLimit(countdown, long, 64<<20, 0); !errors.Is(err, context.DeadlineExceeded) || countdown.left < -1 {
		t.Fatalf("rendering went on: %v, %d", err, countdown.left)
	}
}

// countdownContext ends after it was asked left times.
type countdownContext struct {
	context.Context
	left int
}

func (c *countdownContext) Err() error {
	if c.left--; c.left < 0 {
		return context.DeadlineExceeded
	}
	return nil
}
