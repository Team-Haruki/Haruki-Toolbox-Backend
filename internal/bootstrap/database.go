package bootstrap

import (
	"database/sql"
	"errors"
	"time"

	"github.com/lib/pq"
)

// openTunedSQLDB opens a database/sql pool with explicit sizing. Ent's generated
// Open leaves the database/sql defaults in place (MaxOpenConns=0 → unlimited, which
// can exhaust the server's max_connections; MaxIdleConns=2 → connection churn under
// load), so we open the pool ourselves and wrap it in the Ent driver at the call
// site. ConnMaxLifetime recycles connections so a PG restart or a proxy in front of
// PG does not leave stale connections in the pool.
func openTunedSQLDB(driverName, dataSourceName string, maxOpen, maxIdle int) (*sql.DB, error) {
	if driverName == "postgres" {
		// Checked here because the driver's own error, on the first query, quotes
		// the URL with its password.
		if _, err := pq.NewConnector(dataSourceName); err != nil {
			return nil, errors.New("the PostgreSQL URL cannot be parsed; percent-encode special characters in the user name and password")
		}
	}
	db, err := sql.Open(driverName, dataSourceName)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(5 * time.Minute)
	return db, nil
}
