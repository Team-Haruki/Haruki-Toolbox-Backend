package bootstrap

import (
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/authorizesocialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/connection"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/connectionaccount"
)

// expectConnectionColumns answers the check with all columns but one, or without
// a whole table if column is empty.
func expectConnectionColumns(mock sqlmock.Sqlmock, table, column string) {
	rows := sqlmock.NewRows([]string{"table_name", "column_name"})
	for name, columns := range map[string][]string{
		connection.Table:                  connection.Columns,
		connectionaccount.Table:           connectionaccount.Columns,
		authorizesocialplatforminfo.Table: authorizesocialplatforminfo.Columns,
	} {
		for _, c := range columns {
			if name != table || column != "" && column != c {
				rows.AddRow(name, c)
			}
		}
	}
	mock.ExpectQuery(regexp.QuoteMeta(connectionColumnsSQL)).WillReturnRows(rows)
}

func TestConnectionsSchemaValidation(t *testing.T) {
	for _, missing := range []struct{ table, column string }{
		{},
		{connection.Table, ""},
		{connection.Table, connection.FieldVerified},
		{connectionaccount.Table, ""},
		{authorizesocialplatforminfo.Table, authorizesocialplatforminfo.FieldConfirmation},
	} {
		client, mock := newBootstrapSQLMockClient(t)
		expectConnectionColumns(mock, missing.table, missing.column)
		err := validateConnectionsSchema(t.Context(), client)
		if (err == nil) != (missing.table == "") {
			t.Fatalf("without %v: %v", missing, err)
		}
		if err != nil {
			assertSchemaHint(t, err, missing.table+"."+missing.column, "connections schema migration")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}
