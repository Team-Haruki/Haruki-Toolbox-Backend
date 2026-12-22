package nuverserestore

import (
	"fmt"
	"strings"
)

// A row is an array of values without names, so a schema that is not the one of
// the game puts values under the wrong names. A row shows it in two ways: a value
// has another type than its column, or the length differs, because the game
// writes every column, nil included.
//
//   - A value of another type: the columns moved. The whole list is left as the
//     game sent it, so nobody reads a value under the wrong name. The lists at
//     one path, such as the episodes of all cards, hold the same record, so they
//     are left together: a row that fits by chance is not better than the rest.
//   - A longer row: the game appended a column. The known columns are restored
//     and the values after them dropped. Those have no name to be read by, and
//     the next upload brings them again once the schema knows them.
//   - A shorter row: the game is older than the schema. What it has is restored.
//
// The lists that gamemerge accumulates are stricter: a row of another length
// does not fit them either. An upload adds to them and replaces nothing, so a
// row under wrong names would stay for good. The merge takes records only, so
// rows that are left as arrays never reach the saved history.
//
// A different length may also hide a move between columns of the same type, and
// nothing in the row tells. So a mismatch of either kind is always reported.

// SuiteFieldMismatch says how the rows of one list differ from the schema. It
// holds names from the schema and counts, never content, and is safe to log.
type SuiteFieldMismatch struct {
	Field   string `json:"field"`             // path of the list, such as "userCards.episodes"
	Rows    int    `json:"rows"`              // entries that are not records yet
	Misfits int    `json:"misfits,omitempty"` // rows that cannot be the record of the schema; the list stays as it was sent
	Longer  int    `json:"longer,omitempty"`  // rows with values after the last known column, which are dropped
	Shorter int    `json:"shorter,omitempty"` // rows that end before the last known column
}

func (m SuiteFieldMismatch) String() string { return m.Field + " (" + m.counts() + ")" }

func (m SuiteFieldMismatch) counts() string {
	var kinds []string
	for _, kind := range []struct {
		name string
		rows int
	}{{"not fitting", m.Misfits}, {"longer", m.Longer}, {"shorter", m.Shorter}} {
		if kind.rows > 0 {
			kinds = append(kinds, fmt.Sprintf("%d %s", kind.rows, kind.name))
		}
	}
	return fmt.Sprintf("%s of %d rows", strings.Join(kinds, ", "), m.Rows)
}

// rowCount is what a document holds for one record.
type rowCount struct {
	rows, misfits, longer, shorter int
}

// survey counts the rows of every record, by recordDef.id. It is made before any
// row is restored, so that restoring can refuse the document or leave a list
// alone without undoing anything.
type survey []rowCount

func (r *SuiteRestorer) survey(data map[string]any) survey {
	found := make(survey, len(r.records))
	for _, rec := range r.lists {
		if items, ok := data[rec.path].([]any); ok {
			found.count(items, rec)
		}
	}
	return found
}

func (s survey) count(items []any, rec *recordDef) {
	count := &s[rec.id]
	for _, item := range items {
		switch row := item.(type) {
		case nil:
		case []any:
			count.rows++
			if !rec.fits(row) {
				count.misfits++
				continue
			}
			switch {
			case len(row) > len(rec.fields):
				count.longer++
			case len(row) < len(rec.fields):
				count.shorter++
			}
			if !rec.nested {
				continue
			}
			for i, value := range row[:min(len(row), len(rec.fields))] {
				if children := rec.fields[i].Children; children != nil {
					if items, ok := value.([]any); ok {
						s.count(items, children)
					}
				}
			}
		case map[string]any:
			if !rec.nested {
				continue
			}
			for _, def := range rec.fields {
				if def.Children != nil {
					if items, ok := row[def.Key].([]any); ok {
						s.count(items, def.Children)
					}
				}
			}
		default:
			count.rows++
			count.misfits++
		}
	}
}

// restorable counts the rows that restoring turns into maps. It is an upper
// bound: rows nested in a list that stays an array are counted as well.
func (s survey) restorable() int {
	rows := 0
	for _, count := range s {
		if count.misfits == 0 {
			rows += count.rows
		}
	}
	return rows
}

// fits reports whether every value of a row can belong to the column it is at.
func (rec *recordDef) fits(row []any) bool {
	if !rec.positional || rec.exact && len(row) != len(rec.fields) {
		return false
	}
	for i, value := range row[:min(len(row), len(rec.fields))] {
		if !rec.fields[i].Type.accepts(value) {
			return false
		}
	}
	return true
}

// columnType is what the schema says about the values of a column.
type columnType struct {
	kind  columnKind
	items *columnType // of a listColumn
}

type columnKind uint8

const (
	anyColumn columnKind = iota // the schema is of no help
	integerColumn
	numberColumn
	stringColumn
	booleanColumn
	listColumn
	recordColumn
)

var recordList = columnType{kind: listColumn, items: &columnType{kind: recordColumn}}

// accepts reports whether value can be of type t. Nil always can: it stands for
// an absent value, and schemas do not mark every column that may be absent.
func (t *columnType) accepts(value any) bool {
	if value == nil {
		return true
	}
	ok := true
	switch t.kind {
	case integerColumn:
		return integer(value)
	case numberColumn:
		return numeric(value)
	case stringColumn:
		_, ok = value.(string)
	case booleanColumn:
		_, ok = value.(bool)
	case recordColumn:
		if _, ok = value.([]any); !ok {
			_, ok = value.(map[string]any)
		}
	case listColumn:
		var items []any
		items, ok = value.([]any)
		for _, item := range items {
			ok = ok && t.items.accepts(item)
		}
	}
	return ok
}
