package bootstrap

import (
	"database/sql"
	"errors"
	"strconv"
	"strings"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/slowlog"

	"github.com/lib/pq"
)

const (
	// postgresConnectTimeout covers the dial and the handshake of a connection.
	// connect_timeout in the URL replaces it.
	postgresConnectTimeout = 5 * time.Second

	// toolboxStatementTimeout ends a statement on the server when nobody has
	// cancelled it. No request with a deadline of its own runs longer: it is the
	// time an administrator request gets.
	toolboxStatementTimeout = harukiAPIHelper.AdminRequestTimeout

	// toolboxLockTimeout ends a wait for a row, table or advisory lock. A step of
	// the start-up migration may use all of its time for one, and callers that take
	// an advisory lock give up earlier on their own.
	toolboxLockTimeout = startupDependencyTimeout
)

// openToolboxSQLDB opens a pool on the Toolbox database whose sessions have
// server-side limits. A limit that the URL sets stays as it is. Do not add
// idle_in_transaction_session_timeout: a transfer job holds its advisory lock in
// an idle transaction until the new code is stored, and the Hydra grant lock pool
// works the same way.
func openToolboxSQLDB(driverName, dataSourceName string, maxOpen, maxIdle int) (*sql.DB, error) {
	return openSQLDB(driverName, dataSourceName, maxOpen, maxIdle, map[string]time.Duration{
		"statement_timeout": toolboxStatementTimeout,
		"lock_timeout":      toolboxLockTimeout,
	})
}

// openTunedSQLDB opens a database/sql pool with explicit sizing. Ent's generated
// Open leaves the database/sql defaults in place (MaxOpenConns=0 → unlimited, which
// can exhaust the server's max_connections; MaxIdleConns=2 → connection churn under
// load), so we open the pool ourselves and wrap it in the Ent driver at the call
// site. ConnMaxLifetime recycles connections so a PG restart or a proxy in front of
// PG does not leave stale connections in the pool.
func openTunedSQLDB(driverName, dataSourceName string, maxOpen, maxIdle int) (*sql.DB, error) {
	return openSQLDB(driverName, dataSourceName, maxOpen, maxIdle, nil)
}

func openSQLDB(driverName, dataSourceName string, maxOpen, maxIdle int, serverLimits map[string]time.Duration) (*sql.DB, error) {
	var db *sql.DB
	if driverName == "postgres" {
		cfg, err := pq.NewConfig(dataSourceName)
		if err != nil {
			// The driver's own error quotes the URL with its password.
			return nil, errors.New("the PostgreSQL URL cannot be parsed; percent-encode special characters in the user name and password")
		}
		if cfg.ConnectTimeout <= 0 {
			cfg.ConnectTimeout = postgresConnectTimeout
		}
		for name, limit := range serverLimits {
			if _, set := cfg.Runtime[name]; set || strings.Contains(cfg.Options, name) {
				continue
			}
			if cfg.Runtime == nil {
				cfg.Runtime = make(map[string]string, len(serverLimits))
			}
			cfg.Runtime[name] = strconv.FormatInt(limit.Milliseconds(), 10)
		}
		db = sql.OpenDB(slowlog.Connector(cfg.Database, postgresConnector{cfg: cfg}))
	} else {
		var err error
		if db, err = sql.Open(driverName, dataSourceName); err != nil {
			return nil, err
		}
	}
	db.SetMaxOpenConns(maxOpen)
	db.SetMaxIdleConns(maxIdle)
	db.SetConnMaxLifetime(30 * time.Minute)
	db.SetConnMaxIdleTime(5 * time.Minute)
	return db, nil
}
