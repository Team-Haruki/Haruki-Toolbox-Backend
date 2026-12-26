package bootstrap

import (
	"context"
	"fmt"

	db "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/authorizesocialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/connection"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/connectionaccount"
)

const connectionColumnsSQL = `SELECT table_name, column_name FROM information_schema.columns WHERE table_schema = 'public' AND table_name IN ('connections', 'connection_accounts', 'authorize_social_platform_infos')`

// validateConnectionsSchema stops the start when a column for the connections is
// missing: also while they are switched off, reading the social accounts of a
// user and their grants needs all of them.
func validateConnectionsSchema(ctx context.Context, client *db.Client) error {
	sqlDB := client.SQLDB()
	if sqlDB == nil {
		return fmt.Errorf("underlying SQL DB is unavailable")
	}
	rows, err := sqlDB.QueryContext(ctx, connectionColumnsSQL)
	if err != nil {
		return fmt.Errorf("inspect connections: %w", err)
	}
	defer rows.Close()
	present := map[string]bool{}
	for rows.Next() {
		var table, column string
		if err := rows.Scan(&table, &column); err != nil {
			return err
		}
		present[table+"."+column] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for table, columns := range map[string][]string{
		connection.Table:                  connection.Columns,
		connectionaccount.Table:           connectionaccount.Columns,
		authorizesocialplatforminfo.Table: {authorizesocialplatforminfo.FieldConfirmation},
	} {
		for _, column := range columns {
			if !present[table+"."+column] {
				return fmt.Errorf("%s.%s is missing; apply the connections schema migration (see the operations docs) or enable backend.auto_migrate", table, column)
			}
		}
	}
	return nil
}
