package nuverserestore

import (
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsonvalue"
)

// suiteOf returns a restorer for a schema with the given fields, each a list of
// records with the given columns.
func suiteOf(t *testing.T, lists map[string]string) *SuiteRestorer {
	t.Helper()
	var fields []string
	for name, columns := range lists {
		fields = append(fields, fmt.Sprintf(`{"name":%q,"msgpack_key":%q,"type":%s}`, name, name, recordsOf(name+"Record", columns)))
	}
	r, err := NewSuiteFromBytes([]byte(`{"type":"record","name":"SuiteUser","fields":[` + strings.Join(fields, ",") + `]}`))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func recordsOf(name, columns string) string {
	return fmt.Sprintf(`{"type":"array","items":{"type":"record","name":%q,"fields":[%s]}}`, name, columns)
}

const gachaColumns = `{"name":"count","type":"int","msgpack_key":0},
	{"name":"gachaId","type":"int","msgpack_key":1},
	{"name":"status","type":["null","string"],"msgpack_key":2}`

func gacha(count, gachaID int64, status string) map[string]any {
	return map[string]any{"count": count, "gachaId": gachaID, "status": status}
}

func TestRestoreFollowsARowOnlyAsFarAsItFitsTheSchema(t *testing.T) {
	good := []any{int64(2), int64(8), "ok"}
	tests := map[string]struct {
		rows     []any
		restored []any // nil when the list has to stay as it was sent
		mismatch SuiteFieldMismatch
	}{
		"all columns match": {
			rows:     []any{good, nil, gacha(3, 9, "ok")},
			restored: []any{gacha(2, 8, "ok"), nil, gacha(3, 9, "ok")},
		},
		"nil fits every column": {
			rows:     []any{[]any{nil, int64(7), nil}},
			restored: []any{map[string]any{"gachaId": int64(7)}},
		},
		"a column was appended": {
			rows:     []any{[]any{int64(1), int64(7), "ok", int64(999)}, good},
			restored: []any{gacha(1, 7, "ok"), gacha(2, 8, "ok")},
			mismatch: SuiteFieldMismatch{Rows: 2, Longer: 1},
		},
		"a column is not there yet": {
			rows:     []any{[]any{int64(1), int64(7)}},
			restored: []any{map[string]any{"count": int64(1), "gachaId": int64(7)}},
			mismatch: SuiteFieldMismatch{Rows: 1, Shorter: 1},
		},
		"a column was inserted": {
			rows:     []any{[]any{int64(1), int64(555), int64(7), "ok"}, good, gacha(3, 9, "ok")},
			mismatch: SuiteFieldMismatch{Rows: 2, Misfits: 1},
		},
		"a column was removed": {
			rows:     []any{[]any{int64(7), "ok"}},
			mismatch: SuiteFieldMismatch{Rows: 1, Misfits: 1},
		},
		"a column changed its type": {
			rows:     []any{[]any{int64(1), int64(7), true}},
			mismatch: SuiteFieldMismatch{Rows: 1, Misfits: 1},
		},
		"the entries are no records": {
			rows:     []any{int64(1), "x", good},
			mismatch: SuiteFieldMismatch{Rows: 3, Misfits: 2},
		},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			r := suiteOf(t, map[string]string{"gachas": gachaColumns, "others": gachaColumns})
			want := map[string]any{"gachas": test.restored, "others": []any{gacha(2, 8, "ok")}}
			if test.restored == nil {
				want["gachas"] = slices.Clone(test.rows)
			}
			got, report := r.RestoreFieldsWithReport(map[string]any{"gachas": test.rows, "others": []any{good}})
			if !reflect.DeepEqual(got, want) {
				t.Errorf("restored %v\nwant %v", got, want)
			}
			var mismatches []SuiteFieldMismatch
			if test.mismatch != (SuiteFieldMismatch{}) {
				test.mismatch.Field = "gachas"
				mismatches = append(mismatches, test.mismatch)
			}
			if !reflect.DeepEqual(report.Mismatches, mismatches) {
				t.Errorf("mismatches %v, want %v", report.Mismatches, mismatches)
			}
			var failed []string
			restored := 2
			if test.restored == nil {
				failed, restored = []string{"gachas"}, 1
			}
			if !reflect.DeepEqual(report.FailedFields, failed) || report.RestoredFields != restored {
				t.Errorf("restored %d fields and failed %v, want %d and %v", report.RestoredFields, report.FailedFields, restored, failed)
			}
		})
	}
}

// Rows of the same length and types cannot show that a column moved, so the
// longer row is all there is to tell the operator.
func TestRestoreReportsAMoveBetweenColumnsOfOneType(t *testing.T) {
	r := suiteOf(t, map[string]string{"exchanges": `{"name":"id","type":"int","msgpack_key":0},{"name":"remaining","type":"int","msgpack_key":1}`})
	_, report := r.RestoreFieldsWithReport(map[string]any{"exchanges": []any{[]any{int64(1), int64(555), int64(7)}}})
	if len(report.Mismatches) != 1 || report.Mismatches[0].String() != "exchanges (1 longer of 1 rows)" {
		t.Fatalf("mismatches %v", report.Mismatches)
	}
}

// Nothing replaces a wrong record in the lists that uploads add to, so there and
// in their nested lists a different length is enough to leave the rows alone.
func TestRestoreRequiresTheExactLengthForHistories(t *testing.T) {
	columns := `{"name":"eventId","type":"int","msgpack_key":0},{"name":"rewards","msgpack_key":1,"type":` + recordsOf("Reward", `{"name":"id","type":"int","msgpack_key":0}`) + `}`
	r := suiteOf(t, map[string]string{"userEvents": columns, "events": columns})
	for name, test := range map[string]struct {
		row  func() []any
		want string
	}{
		"exact":          {func() []any { return []any{int64(1), []any{[]any{int64(2)}}} }, "[]"},
		"longer":         {func() []any { return []any{int64(1), nil, int64(3)} }, "[events (1 longer of 1 rows) userEvents (1 not fitting of 1 rows)]"},
		"shorter":        {func() []any { return []any{int64(1)} }, "[events (1 shorter of 1 rows) userEvents (1 not fitting of 1 rows)]"},
		"longer reward":  {func() []any { return []any{int64(1), []any{[]any{int64(2), int64(3)}}} }, "[events.rewards (1 longer of 1 rows) userEvents.rewards (1 not fitting of 1 rows)]"},
		"shorter reward": {func() []any { return []any{int64(1), []any{[]any{}}} }, "[events.rewards (1 shorter of 1 rows) userEvents.rewards (1 not fitting of 1 rows)]"},
	} {
		data := map[string]any{"userEvents": []any{test.row()}, "events": []any{test.row()}}
		_, report := r.RestoreFieldsWithReport(data)
		if got := fmt.Sprint(report.Mismatches); got != test.want {
			t.Errorf("%s: mismatches %s, want %s", name, got, test.want)
		}
		sent := test.row()
		var want any = sent
		switch name {
		case "exact":
			want = map[string]any{"eventId": int64(1), "rewards": []any{map[string]any{"id": int64(2)}}}
		case "longer reward", "shorter reward":
			want = map[string]any{"eventId": int64(1), "rewards": sent[1]}
		}
		if got := data["userEvents"].([]any)[0]; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: restored %v, want %v", name, got, want)
		}
	}
}

func cardSuite(t *testing.T) *SuiteRestorer {
	t.Helper()
	return suiteOf(t, map[string]string{"cards": `{"name":"cardId","type":"int","msgpack_key":0},
		{"name":"episodes","msgpack_key":1,"type":` + recordsOf("Episode", `{"name":"episodeId","type":"int","msgpack_key":0},
			{"name":"reasons","type":{"type":"array","items":["null","string"]},"msgpack_key":1}`) + `}`})
}

// Only the innermost list that does not fit stays as it was sent.
func TestRestoreChecksNestedListsOnTheirOwn(t *testing.T) {
	episodes := func(reason any) []any { return []any{[]any{int64(5), []any{"level", nil, reason}}} }
	restoredEpisodes := []any{map[string]any{"episodeId": int64(5), "reasons": []any{"level", nil, "rank"}}}
	tests := map[string]struct {
		card   any
		want   any
		report string
	}{
		"fits":                       {[]any{int64(1), episodes("rank")}, map[string]any{"cardId": int64(1), "episodes": restoredEpisodes}, "[]"},
		"the nested rows do not fit": {[]any{int64(1), episodes(int64(3))}, map[string]any{"cardId": int64(1), "episodes": episodes(int64(3))}, "[cards.episodes (1 not fitting of 1 rows)]"},
		"in a card sent as a map":    {map[string]any{"cardId": int64(1), "episodes": episodes(true)}, map[string]any{"cardId": int64(1), "episodes": episodes(true)}, "[cards.episodes (1 not fitting of 1 rows)]"},
		"another list moved there":   {[]any{int64(1), []any{int64(3)}, episodes("rank")}, []any{int64(1), []any{int64(3)}, episodes("rank")}, "[cards (1 not fitting of 1 rows)]"},
		"no list moved there":        {[]any{int64(1), "new"}, []any{int64(1), "new"}, "[cards (1 not fitting of 1 rows)]"},
		"the nested rows are longer": {[]any{int64(1), []any{[]any{int64(5), nil, "new"}}}, map[string]any{"cardId": int64(1), "episodes": []any{map[string]any{"episodeId": int64(5)}}}, "[cards.episodes (1 longer of 1 rows)]"},
	}
	for name, test := range tests {
		data := map[string]any{"cards": []any{test.card}}
		_, report := cardSuite(t).RestoreFieldsWithReport(data)
		if got := data["cards"].([]any)[0]; !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: restored %v, want %v", name, got, test.want)
		}
		if got := fmt.Sprint(report.Mismatches); got != test.report {
			t.Errorf("%s: mismatches %s, want %s", name, got, test.report)
		}
	}
}

// A record that the schema knows as a map has columns in no particular order.
// The game sent the harvest maps that way before it numbered their columns.
func TestRestoreDoesNotGuessThePositionsOfNamedColumns(t *testing.T) {
	drop := []any{"mysekai_material", int64(24), int64(-3), int64(7), int64(10), int64(13), "before_drop", int64(2), nil}
	harvest := func() []any { return []any{[]any{int64(5), []any{}, []any{drop}}} }
	data := map[string]any{
		HarvestMaps:  harvest(),
		"userStamps": []any{[]any{int64(1), int64(2)}},
		"userAreas":  []any{map[string]any{"areaId": int64(1), "actionSets": []any{[]any{int64(3), "read"}}}},
	}
	_, report := shippedSuite(t).RestoreFieldsWithReport(data)
	want := map[string]any{
		HarvestMaps:  harvest(),
		"userStamps": []any{map[string]any{"stampId": int64(1), "obtainedAt": int64(2)}},
		"userAreas":  []any{map[string]any{"areaId": int64(1), "actionSets": []any{map[string]any{"id": int64(3), "status": "read"}}}},
	}
	if !reflect.DeepEqual(data, want) {
		t.Errorf("restored %v\nwant %v", data, want)
	}
	if !reflect.DeepEqual(report.FailedFields, []string{HarvestMaps}) || report.RestoredFields != 2 {
		t.Errorf("report %+v", report)
	}
}

// One row that does not fit shows that the schema is behind for the record, also
// where the other rows happen to fit.
func TestRestoreJudgesAllListsAtOnePathTogether(t *testing.T) {
	document := func() map[string]any {
		return map[string]any{"cards": []any{
			[]any{int64(1), []any{[]any{int64(5), []any{"level"}}}},
			[]any{int64(2), []any{[]any{int64(6), []any{true}}}},
		}}
	}
	sent := document()["cards"].([]any)
	data := document()
	_, report := cardSuite(t).RestoreFieldsWithReport(data)
	want := map[string]any{"cards": []any{
		map[string]any{"cardId": int64(1), "episodes": sent[0].([]any)[1]},
		map[string]any{"cardId": int64(2), "episodes": sent[1].([]any)[1]},
	}}
	if !reflect.DeepEqual(data, want) {
		t.Errorf("restored %v\nwant %v", data, want)
	}
	if got := fmt.Sprint(report.Mismatches); got != "[cards.episodes (1 not fitting of 2 rows)]" {
		t.Errorf("mismatches %s", got)
	}
}

func TestRowsOfARecordWithoutNamedColumnsStayArrays(t *testing.T) {
	r := suiteOf(t, map[string]string{"cards": `{"name":"cardId","type":"int","msgpack_key":0},{"name":"extras","msgpack_key":1,"type":` + recordsOf("Extra", "") + `}`})
	data := map[string]any{"cards": []any{[]any{int64(1), []any{[]any{int64(7)}}}}}
	_, report := r.RestoreFieldsWithReport(data)
	if want := []any{map[string]any{"cardId": int64(1), "extras": []any{[]any{int64(7)}}}}; !reflect.DeepEqual(data["cards"], want) {
		t.Errorf("restored %v, want %v", data["cards"], want)
	}
	if !slices.Equal(report.FailedFields, []string{"cards.extras"}) || len(r.BrokenRecords()) != 0 {
		t.Errorf("failed fields %v, broken records %v", report.FailedFields, r.BrokenRecords())
	}
}

func TestBrokenKeysDisableOnlyTheirRecord(t *testing.T) {
	columns := func(keys ...string) string {
		var out []string
		for i, key := range keys {
			out = append(out, fmt.Sprintf(`{"name":"c%d","type":"int","msgpack_key":%s}`, i, key))
		}
		return strings.Join(out, ",")
	}
	for name, broken := range map[string]string{
		"gap":           columns("0", "1", "3"),
		"starts at one": columns("1", "2", "3"),
		"negative":      columns("-1", "0", "1"),
		"duplicate":     columns("0", "1", "1"),
		"mixed":         columns("0", "1", `"c2"`),
		"unnamed":       `{"name":"c0","type":"int","msgpack_key":0},{"type":"int","msgpack_key":1},{"name":"c2","type":"int","msgpack_key":2}`,
	} {
		t.Run(name, func(t *testing.T) {
			r := suiteOf(t, map[string]string{
				"broken": broken,
				"good":   columns("2", "0", "1"),
				"cards":  `{"name":"cardId","type":"int","msgpack_key":0},{"name":"episodes","msgpack_key":1,"type":` + recordsOf("Episode", broken) + `}`,
			})
			if got := r.BrokenRecords(); !slices.Equal(got, []string{"Episode", "brokenRecord"}) {
				t.Errorf("broken records %v", got)
			}
			row := func() []any { return []any{int64(10), int64(20), int64(30)} }
			data := map[string]any{"broken": []any{row()}, "good": []any{row()}, "cards": []any{[]any{int64(1), []any{row()}}}}
			_, report := r.RestoreFieldsWithReport(data)
			want := map[string]any{
				"broken": []any{row()},
				"good":   []any{map[string]any{"c1": int64(10), "c2": int64(20), "c0": int64(30)}},
				"cards":  []any{map[string]any{"cardId": int64(1), "episodes": []any{row()}}},
			}
			if !reflect.DeepEqual(data, want) {
				t.Errorf("restored %v\nwant %v", data, want)
			}
			if !slices.Equal(report.FailedFields, []string{"broken", "cards.episodes"}) {
				t.Errorf("failed fields %v", report.FailedFields)
			}
		})
	}
}

func TestShippedSchemasHaveNoBrokenRecords(t *testing.T) {
	for _, file := range []string{"suite_user.avsc", "suite_user_cn_6.4.0.avsc"} {
		r, err := NewSuiteFromFile("../../../data/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if broken := r.BrokenRecords(); len(broken) != 0 {
			t.Errorf("%s: broken records %v", file, broken)
		}
	}
	if _, report := shippedSuite(t).RestoreFieldsWithReport(suiteDocument(t)); len(report.Mismatches) != 0 || report.RestoredFields != 12 {
		t.Errorf("report %+v", report)
	}
}

func TestColumnTypesAcceptWhatTheGameEncodes(t *testing.T) {
	const record = `{"type":"record","name":"R","fields":[]}`
	values := map[string]any{
		"int8": int8(1), "uint64": uint64(math.MaxUint64), "integral float": float32(2), "fraction": 0.5,
		"number": jsonvalue.Number("3"), "string": "x", "bool": true, "binary": []byte("x"),
		"empty list": []any{}, "integers": []any{int8(1), nil}, "strings": []any{"x"}, "row": []any{[]any{}}, "records": []any{map[string]any{}}, "record": map[string]any{},
	}
	integers := []string{"int8", "integral float", "number", "uint64"}
	everything := slices.Sorted(func(yield func(string) bool) {
		for name := range values {
			if !yield(name) {
				return
			}
		}
	})
	lists := []string{"empty list", "integers", "records", "row", "strings"}
	for schema, want := range map[string][]string{
		`"int"`:                                  integers,
		`["null","long"]`:                        integers,
		`{"type":"long","logicalType":"millis"}`: integers,
		`["float","null"]`:                       {"fraction", "int8", "integral float", "number", "uint64"},
		`"string"`:                               {"string"},
		`"boolean"`:                              {"bool"},
		`{"type":"array","items":"int"}`:         {"empty list", "integers"},
		`{"type":"array","items":["null","string"]}`: {"empty list", "strings"},
		`{"type":"array","items":` + record + `}`:    {"empty list", "records", "row"},
		record: append(slices.Clone(lists), "record"),
		// Nothing is known about these, so nothing is refused.
		`{"type":"array","items":"bytes"}`:               lists,
		`["int","string"]`:                               everything,
		`"bytes"`:                                        everything,
		`{"type":"map","values":"int"}`:                  everything,
		`{"type":"enum","name":"E","symbols":["x","y"]}`: everything,
	} {
		slices.Sort(want)
		r := suiteOf(t, map[string]string{"list": `{"name":"column","msgpack_key":0,"type":` + schema + `}`})
		var accepted []string
		for name, value := range values {
			if r.lists[0].fits([]any{value}) {
				accepted = append(accepted, name)
			}
		}
		slices.Sort(accepted)
		if !slices.Equal(accepted, want) {
			t.Errorf("%s accepts %v\nwant %v", schema, accepted, want)
		}
	}
}

// Rows that stay arrays take no map each, so they do not count for the limit.
func TestRowsThatAreNotRestoredDoNotCountForTheLimit(t *testing.T) {
	r := suiteOf(t, map[string]string{"gachas": gachaColumns, "others": gachaColumns})
	document := func(rows int) map[string]any {
		return map[string]any{
			"gachas": repeatRows(100, func(int) any { return []any{"moved"} }),
			"others": repeatRows(rows, func(int) any { return []any{int64(1)} }),
		}
	}
	accepted := document(5)
	if _, report, err := r.RestoreFieldsWithLimit(accepted, 5); err != nil || report.RestoredFields != 1 {
		t.Fatalf("report %+v, err %v", report, err)
	}
	if built := countMaps(accepted) - 1; built != 5 {
		t.Fatalf("restored %d rows", built)
	}
	if _, _, err := r.RestoreFieldsWithLimit(document(6), 5); err == nil {
		t.Fatal("a document over the limit was restored")
	}
}
