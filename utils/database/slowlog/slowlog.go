// Package slowlog logs database statements that take long: the verb, the table
// and the time. It never logs parameters or the text of a statement or an error,
// since PostgreSQL quotes values in its errors.
package slowlog

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"regexp"
	"strings"
	"time"

	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/jackc/pgx/v5"
)

// Threshold is the time from which on a statement is slow. Waiting for a free
// connection of the pool does not count; the pool statistics show that.
const Threshold = 500 * time.Millisecond

type statementLog struct {
	database string
	logger   *harukiLogger.Logger
}

func newStatementLog(database string) *statementLog {
	return &statementLog{database: database, logger: harukiLogger.NewLoggerFromGlobal("Database")}
}

func (l *statementLog) observe(query string, elapsed time.Duration, failed bool) {
	if elapsed >= Threshold {
		l.logger.Warnf("slow statement database=%s statement=%q duration=%s failed=%t", l.database, statementName(query), elapsed.Round(time.Millisecond), failed)
	}
}

const identifier = `"?[A-Za-z_]\w{0,62}"?`

var (
	statementVerb = regexp.MustCompile(`^\W*([A-Za-z]{1,16})`)
	// The first alternative takes the FROM of a function such as EXTRACT(EPOCH FROM
	// x), which names no table, out of the way of the second.
	statementTable = regexp.MustCompile(`(?i)\b(?:extract|overlay|substring|trim)\s*\([^()]*?\bfrom\b` +
		`|\b(?:from|into|update|table)\s+(?:only\s+)?(` + identifier + `(?:\.` + identifier + `)?)`)
	selectFunction = regexp.MustCompile(`(?i)^\s*select\s+(` + identifier + `)\s*\(`)
)

// statementName tells statements apart without quoting them: the verb, and the
// first table or else the function that is called. It consists of identifiers
// only, so a literal in the text of a statement does not get through either.
func statementName(query string) string {
	verb := statementVerb.FindStringSubmatch(query)
	if verb == nil {
		return "unknown"
	}
	name := strings.ToUpper(verb[1])
	for _, target := range append(statementTable.FindAllStringSubmatch(query, -1), selectFunction.FindStringSubmatch(query)) {
		if target != nil && target[1] != "" {
			return name + " " + strings.ReplaceAll(target[1], `"`, "")
		}
	}
	return name
}

// Tracer logs the slow statements of a pgx connection. A query ends when its
// rows are closed, so the time includes what the caller does between them.
func Tracer(database string) pgx.QueryTracer { return tracer{newStatementLog(database)} }

type tracer struct{ log *statementLog }

type traceKey struct{}

type trace struct {
	query   string
	started time.Time
}

func (t tracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, traceKey{}, trace{data.SQL, time.Now()})
}

func (t tracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if started, ok := ctx.Value(traceKey{}).(trace); ok {
		t.log.observe(started.query, time.Since(started.started), data.Err != nil)
	}
}

// Connector logs the slow statements of the lib/pq connections that inner opens.
// It times the driver itself, not what the caller does between two rows.
// Statements prepared by the caller are not covered; nothing here prepares any.
func Connector(database string, inner driver.Connector) driver.Connector {
	return &connector{Connector: inner, log: newStatementLog(database)}
}

type connector struct {
	driver.Connector
	log *statementLog
}

func (c *connector) Connect(ctx context.Context) (driver.Conn, error) {
	opened, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	conn, ok := opened.(pqConn)
	if !ok {
		_ = opened.Close()
		return nil, errors.New("the PostgreSQL driver lacks context support")
	}
	return &timedConn{pqConn: conn, log: c.log}, nil
}

// pqConn is everything database/sql looks for in a connection and lib/pq has.
// Embedding it keeps all of that available.
type pqConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.NamedValueChecker
	driver.Pinger
	driver.QueryerContext
	driver.SessionResetter
	driver.Validator
}

type timedConn struct {
	pqConn
	log *statementLog
}

func (c *timedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	started := time.Now()
	result, err := c.pqConn.ExecContext(ctx, query, args)
	c.log.observe(query, time.Since(started), err != nil)
	return result, err
}

func (c *timedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	started := time.Now()
	opened, err := c.pqConn.QueryContext(ctx, query, args)
	elapsed := time.Since(started)
	if rows, ok := opened.(pqRows); ok && err == nil {
		return &timedRows{pqRows: rows, log: c.log, query: query, elapsed: elapsed}, nil
	}
	c.log.observe(query, elapsed, err != nil)
	return opened, err
}

func (c *timedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.pqConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &timedTx{Tx: tx, log: c.log}, nil
}

type timedTx struct {
	driver.Tx
	log *statementLog
}

func (t *timedTx) Commit() error {
	started := time.Now()
	err := t.Tx.Commit()
	t.log.observe("COMMIT", time.Since(started), err != nil)
	return err
}

// pqRows is pqConn for the rows of a query.
type pqRows interface {
	driver.Rows
	driver.RowsColumnTypeDatabaseTypeName
	driver.RowsColumnTypeLength
	driver.RowsColumnTypePrecisionScale
	driver.RowsColumnTypeScanType
	driver.RowsNextResultSet
}

type timedRows struct {
	pqRows
	log     *statementLog
	query   string
	elapsed time.Duration
	failed  bool
}

func (r *timedRows) Next(dest []driver.Value) error {
	started := time.Now()
	err := r.pqRows.Next(dest)
	r.elapsed += time.Since(started)
	r.failed = r.failed || err != nil && err != io.EOF
	return err
}

func (r *timedRows) Close() error {
	started := time.Now()
	err := r.pqRows.Close()
	r.log.observe(r.query, r.elapsed+time.Since(started), r.failed || err != nil)
	return err
}
