package nuverserestore

import (
	"fmt"
	"maps"
	"slices"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/gamemerge"
)

// fieldDef describes one column of a record.
type fieldDef struct {
	Key      string     // field name (always set)
	Type     columnType // what the schema says about the values
	Children *recordDef // non-nil if the column holds a list of records
}

// recordDef describes the entries of one list of records.
type recordDef struct {
	path   string // where the list is, such as "userCards.episodes"
	id     int    // index in SuiteRestorer.records
	nested bool   // a column has Children
	// positional is false when the schema gives the columns no positions. The
	// game sends such records as maps; there is no telling what an array means.
	positional bool
	// exact refuses rows of another length. See the top of suite_survey.go.
	exact  bool
	fields []fieldDef
}

// SuiteRestorer holds parsed field definitions and exposes RestoreFields.
type SuiteRestorer struct {
	lists   []*recordDef // the top-level fields, by name
	records []*recordDef // these and all nested ones, by id
	broken  []string
}

// SuiteRestoreReport describes one in-place suite restore run.
type SuiteRestoreReport struct {
	RestoredFields int
	// FailedFields are the lists that were left as the game sent them, because
	// they hold rows that do not fit the schema.
	FailedFields []string
	// Mismatches are the lists that differ from the schema in any way.
	Mismatches []SuiteFieldMismatch
}

// NewSuiteFromDefinitions creates a SuiteRestorer from StructTool-derived field
// definitions. They name the columns in order and say nothing about the types.
func NewSuiteFromDefinitions(raw map[string][]any) (*SuiteRestorer, error) {
	lists := make(map[string]*recordDef, len(raw))
	for fieldName, defs := range raw {
		parsed, err := parseFieldDefs(defs)
		if err != nil {
			return nil, fmt.Errorf("parse field %s: %w", fieldName, err)
		}
		lists[fieldName] = parsed
	}
	return newSuiteRestorer(lists, nil), nil
}

func newSuiteRestorer(lists map[string]*recordDef, broken []string) *SuiteRestorer {
	r := &SuiteRestorer{broken: broken}
	for _, name := range slices.Sorted(maps.Keys(lists)) {
		r.lists = append(r.lists, lists[name])
		r.register(lists[name], name, gamemerge.IsMergedKey(name))
	}
	return r
}

func (r *SuiteRestorer) register(rec *recordDef, path string, exact bool) {
	rec.path, rec.id, rec.exact = path, len(r.records), exact
	r.records = append(r.records, rec)
	for _, def := range rec.fields {
		if def.Children != nil {
			rec.nested = true
			r.register(def.Children, path+"."+def.Key, exact)
		}
	}
}

// BrokenRecords names the records of the schema that have integer keys which are
// not 0, 1, 2 and so on. Their rows are not restored; everything else is.
func (r *SuiteRestorer) BrokenRecords() []string { return slices.Clone(r.broken) }

// parseFieldDefs converts a raw JSON array of mixed string/array elements
// into a typed record.
func parseFieldDefs(raw []any) (*recordDef, error) {
	result := &recordDef{positional: true, fields: make([]fieldDef, 0, len(raw))}
	for _, elem := range raw {
		switch v := elem.(type) {
		case string:
			result.fields = append(result.fields, fieldDef{Key: v})
		case []any:
			// Nested: ["fieldName", ["subKey1", "subKey2", ...]]
			if len(v) != 2 {
				return nil, fmt.Errorf("nested field def must have 2 elements, got %d", len(v))
			}
			name, ok := v[0].(string)
			if !ok {
				return nil, fmt.Errorf("nested field name must be string, got %T", v[0])
			}
			subRaw, ok := v[1].([]any)
			if !ok {
				return nil, fmt.Errorf("nested field keys must be array, got %T", v[1])
			}
			children, err := parseFieldDefs(subRaw)
			if err != nil {
				return nil, fmt.Errorf("nested field %s: %w", name, err)
			}
			result.fields = append(result.fields, fieldDef{Key: name, Type: recordList, Children: children})
		default:
			return nil, fmt.Errorf("unexpected element type: %T", elem)
		}
	}
	return result, nil
}

// RestoreFields converts array-encoded suite fields to dict format in-place.
// Fields that are already in dict format are left untouched.
// Returns the same map for convenience.
func (r *SuiteRestorer) RestoreFields(data map[string]any) map[string]any {
	r.RestoreFieldsWithReport(data)
	return data
}

// RestoreFieldsWithReport converts suite fields in-place and reports how many
// top-level fields were restored and what did not match the schema. Unknown,
// missing, and already keyed fields are not mismatches.
func (r *SuiteRestorer) RestoreFieldsWithReport(data map[string]any) (map[string]any, SuiteRestoreReport) {
	return data, r.restore(data, r.survey(data))
}

// RestoreFieldsWithLimit is RestoreFieldsWithReport for untrusted documents: it
// changes nothing and answers a *RowLimitError when more than maxRows positional
// rows, nested ones included, would be restored. A maxRows that is not positive
// means DefaultMaxRows.
func (r *SuiteRestorer) RestoreFieldsWithLimit(data map[string]any, maxRows int) (map[string]any, SuiteRestoreReport, error) {
	found := r.survey(data)
	if err := checkRows(found.restorable(), maxRows); err != nil {
		return data, SuiteRestoreReport{}, err
	}
	return data, r.restore(data, found), nil
}

func (r *SuiteRestorer) restore(data map[string]any, found survey) SuiteRestoreReport {
	report := SuiteRestoreReport{}
	for _, rec := range r.lists {
		items, ok := data[rec.path].([]any)
		if !ok {
			continue
		}
		if restored, changed := found.restoreSafely(items, rec); changed {
			data[rec.path] = restored
			report.RestoredFields++
		}
	}
	for id, count := range found {
		if count.misfits == 0 && count.longer == 0 && count.shorter == 0 {
			continue
		}
		path := r.records[id].path
		if count.misfits > 0 {
			report.FailedFields = append(report.FailedFields, path)
		}
		report.Mismatches = append(report.Mismatches, SuiteFieldMismatch{
			Field: path, Rows: count.rows, Misfits: count.misfits, Longer: count.longer, Shorter: count.shorter,
		})
	}
	return report
}

// restoreSafely leaves a list as it is when restoring it panics.
func (s survey) restoreSafely(items []any, rec *recordDef) (restored []any, changed bool) {
	defer func() {
		if recover() != nil {
			s[rec.id].misfits++
			restored, changed = items, false
		}
	}()
	return s.restoreList(items, rec)
}

// restoreList converts each []any element into map[string]any using the
// field definitions. Elements already in dict form are checked for nested
// fields that might still need restoration. A list with rows that do not fit
// stays as it is: the rest of its rows cannot be trusted either.
func (s survey) restoreList(items []any, rec *recordDef) ([]any, bool) {
	if s[rec.id].misfits > 0 {
		return items, false
	}
	var restored []any
	changed := false
	for i, item := range items {
		switch v := item.(type) {
		case []any:
			if restored == nil {
				restored = slices.Clone(items)
			}
			restored[i] = s.arrayToDict(v, rec)
		case map[string]any:
			if rec.nested && s.restoreNestedInDict(v, rec) {
				changed = true
			}
		}
	}
	if restored == nil {
		return items, changed
	}
	return restored, true
}

// arrayToDict converts a single positional array into a keyed map,
// handling nested sub-arrays recursively.
//
// The map is sized by what the row carries, not by the schema: an empty row is
// one byte, and a map for 15 columns takes 1.2 KiB. Every row gets a map of its
// own, because nested fields are restored in place.
func (s survey) arrayToDict(arr []any, rec *recordDef) map[string]any {
	known := arr[:min(len(arr), len(rec.fields))]
	present := 0
	for _, value := range known {
		if value != nil {
			present++
		}
	}
	dict := make(map[string]any, present)
	for i, value := range known {
		if value == nil {
			continue
		}
		def := &rec.fields[i]
		if def.Children != nil {
			// This position contains a nested array of arrays
			if subItems, ok := value.([]any); ok {
				value, _ = s.restoreList(subItems, def.Children)
			}
		}
		dict[def.Key] = value
	}
	return dict
}

func (s survey) restoreNestedInDict(m map[string]any, rec *recordDef) bool {
	changed := false
	for _, def := range rec.fields {
		if def.Children == nil {
			continue
		}
		subItems, ok := m[def.Key].([]any)
		if !ok {
			continue
		}
		if restored, nestedChanged := s.restoreList(subItems, def.Children); nestedChanged {
			m[def.Key] = restored
			changed = true
		}
	}
	return changed
}
