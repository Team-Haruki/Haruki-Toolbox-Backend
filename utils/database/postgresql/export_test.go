package postgresql

import (
	"context"

	entsql "entgo.io/ent/dialect/sql"
)

// Setting reads a PostgreSQL setting as the statements of tx see it.
func (tx *Tx) Setting(ctx context.Context, name string) (string, error) {
	var rows entsql.Rows
	if err := tx.config.driver.Query(ctx, "SELECT current_setting($1)", []any{name}, &rows); err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	return entsql.ScanString(rows)
}
