package nuverserestore

import "fmt"

// DefaultMaxRows bounds the rows restored from one document. The largest suite of
// a region that needs restoring holds 44,000 rows and records in total, the
// largest mysekai document 25,000 (measured in December 2026).
const DefaultMaxRows = 1_000_000

// RowLimitError refuses to restore a document. A positional row may be a single
// byte, but restoring it allocates a map, so the rows are counted before any is
// built and the document is left as it was. It holds counts only.
type RowLimitError struct {
	Rows, Limit int
}

func (e *RowLimitError) Error() string {
	return fmt.Sprintf("document holds %d positional rows to restore, over the limit of %d", e.Rows, e.Limit)
}

func checkRows(rows, limit int) error {
	if limit <= 0 {
		limit = DefaultMaxRows
	}
	if rows > limit {
		return &RowLimitError{Rows: rows, Limit: limit}
	}
	return nil
}

// countRecords counts what restoreList turns into maps, nested records
// included.
func countRecords(value any, defs []definition) int {
	items, _ := value.([]any)
	rows := 0
	for _, item := range items {
		switch v := item.(type) {
		case []any:
			rows++
			for i, d := range defs {
				if d.kind == "array" && i < len(v) {
					rows += countRecords(v[i], d.children)
				}
			}
		case map[string]any:
			for _, d := range defs {
				if d.kind == "array" {
					rows += countRecords(v[d.name], d.children)
				}
			}
		}
	}
	return rows
}
