package nuverserestore

import (
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"testing"
)

func fifteenColumns(t *testing.T) *SuiteRestorer {
	t.Helper()
	defs := make([]any, 15)
	for i := range defs {
		defs[i] = fmt.Sprintf("column%d", i)
	}
	r, err := NewSuiteFromDefinitions(map[string][]any{"rows": defs})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func allocatedBy(run func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	run()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

// A map sized for the 15 columns took 1.2 KiB for every row, 240 MiB here.
func TestEmptyRowsDoNotAllocateTheWholeSchema(t *testing.T) {
	r := fifteenColumns(t)
	const rows = 200_000
	for name, row := range map[string][]any{"empty": {}, "nil only": {nil, nil}} {
		items := make([]any, rows)
		for i := range items {
			items[i] = row
		}
		data := map[string]any{"rows": items}
		if allocated := allocatedBy(func() { r.RestoreFields(data) }); allocated > rows*200 {
			t.Errorf("%s: %d rows allocated %d bytes, %d each", name, rows, allocated, allocated/rows)
		}
		// Nested fields are restored in place, so no two rows may share a map.
		restored := data["rows"].([]any)
		restored[0].(map[string]any)["probe"] = true
		if len(restored) != rows || len(restored[1].(map[string]any)) != 0 {
			t.Errorf("%s: rows share a map", name)
		}
	}
}

func nestedRestorer(t *testing.T) *SuiteRestorer {
	t.Helper()
	r, err := NewSuiteFromDefinitions(map[string][]any{
		"decks":  {"id", []any{"cards", []any{"cardId", []any{"skills", []any{"skillId"}}}}},
		"plain":  {"a", "b"},
		"unused": {"a"},
	})
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func nestedDocument() map[string]any {
	return map[string]any{
		"decks": []any{
			[]any{1, []any{[]any{10, []any{[]any{100}, []any{}}}, []any{11}}},                               // 1 + 2 + 2
			map[string]any{"id": 2, "cards": []any{[]any{12}, map[string]any{"skills": []any{[]any{101}}}}}, // 0 + 1 + 1
			[]any{3, nil}, // 1
			"neither",
		},
		"plain": []any{[]any{}, map[string]any{"a": []any{[]any{}}}, nil, []any{1, []any{[]any{}}, 3}}, // 2
		"other": []any{[]any{}, []any{}},
	}
}

func countMaps(v any) int {
	n := 0
	switch v := v.(type) {
	case map[string]any:
		n = 1
		for _, child := range v {
			n += countMaps(child)
		}
	case []any:
		for _, child := range v {
			n += countMaps(child)
		}
	}
	return n
}

func TestRestoreFieldsWithLimitCountsNestedRowsBeforeAnyIsBuilt(t *testing.T) {
	r := nestedRestorer(t)
	const rows = 10
	refused := nestedDocument()
	before := countMaps(refused)
	restored, report, err := r.RestoreFieldsWithLimit(refused, rows-1)
	limit, ok := errors.AsType[*RowLimitError](err)
	if !ok || limit.Rows != rows || limit.Limit != rows-1 || report.RestoredFields != 0 {
		t.Fatalf("report %+v, err %v", report, err)
	}
	if !reflect.DeepEqual(restored, nestedDocument()) {
		t.Fatalf("a refused document was changed: %v", restored)
	}

	accepted := nestedDocument()
	if _, report, err = r.RestoreFieldsWithLimit(accepted, rows); err != nil || report.RestoredFields != 2 {
		t.Fatalf("report %+v, err %v", report, err)
	}
	if built := countMaps(accepted) - before; built != rows {
		t.Fatalf("the count said %d rows, the restore built %d", rows, built)
	}
	if want := r.RestoreFields(nestedDocument()); !reflect.DeepEqual(accepted, want) {
		t.Fatalf("the limit changed the result: %v, want %v", accepted, want)
	}
}

// The default applies without configuration, and refusing costs nothing.
func TestRestoreRefusesMoreRowsThanTheDefaultWithoutAllocating(t *testing.T) {
	r := fifteenColumns(t)
	items := make([]any, DefaultMaxRows+1)
	row := []any{int64(1)}
	for i := range items {
		items[i] = row
	}
	var err error
	if allocated := allocatedBy(func() { _, _, err = r.RestoreFieldsWithLimit(map[string]any{"rows": items}, 0) }); allocated > 1<<20 {
		t.Errorf("the refusal allocated %d bytes", allocated)
	}
	if _, ok := errors.AsType[*RowLimitError](err); !ok {
		t.Fatalf("err = %v", err)
	}
	if _, _, err := r.RestoreFieldsWithLimit(map[string]any{"rows": items[1:]}, 0); err != nil {
		t.Fatalf("refused at the limit: %v", err)
	}
}

func TestMysekaiRestorerCountsRecordsBeforeBuildingThem(t *testing.T) {
	r := typedRestorer(t)
	record := func() []any { return []any{int64(1), true, 0.5, nil, []any{[]any{int64(7)}, []any{int64(8)}}} } // 3 rows
	document := func() map[string]any {
		return map[string]any{
			HarvestMaps:        []any{record(), map[string]any{"children": []any{[]any{int64(9)}}}}, // 3 + 1
			"updatedResources": map[string]any{HarvestMaps: []any{record()}},                        // 3
		}
	}
	for limit, want := range map[int]bool{6: false, 7: true, 0: true} {
		r.maxRows = limit
		restored, err := r.Document("cn", document())
		if (err == nil) != want {
			t.Fatalf("limit %d: err = %v", limit, err)
		}
		if refused, ok := errors.AsType[*RowLimitError](err); !want && (!ok || refused.Rows != 7) {
			t.Fatalf("limit %d: err = %v", limit, err)
		}
		if built := countMaps(restored) - countMaps(document()); want && built != 7 {
			t.Fatalf("built %d records", built)
		}
	}
	raw := []byte(`[[1,true,0.5,null,[[7],[8]]]]`)
	r.maxRows = 2
	if _, err := r.JSONWithLimit("cn", raw, 1<<10); err == nil {
		t.Fatal("a stored column over the limit was restored")
	}
	r.maxRows = 3
	if _, err := r.JSONWithLimit("cn", raw, 1<<10); err != nil {
		t.Fatal(err)
	}
}
