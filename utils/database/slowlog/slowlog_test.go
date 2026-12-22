package slowlog

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/jackc/pgx/v5"
)

func TestStatementNameHoldsIdentifiersOnly(t *testing.T) {
	for query, want := range map[string]string{
		`SELECT "users"."id", "users"."name" FROM "users" WHERE "users"."id" = $1 LIMIT 2`:           "SELECT users",
		`INSERT INTO "upload_logs" ("server") VALUES ($1) ON CONFLICT DO UPDATE SET x = 1`:           "INSERT upload_logs",
		"update \"users\" set name = 'FROM secret_name'":                                             "UPDATE users",
		"\n\tDELETE FROM ONLY public.sessions WHERE token = 'secret'":                                "DELETE public.sessions",
		`WITH measured AS MATERIALIZED (SELECT a FROM "suite" WHERE id = $1) SELECT a FROM measured`: "WITH suite",
		"SELECT pg_advisory_xact_lock(hashtextextended($1, 452731))":                                 "SELECT pg_advisory_xact_lock",
		// The registration and upload counts of the statistics timeseries.
		"SELECT EXTRACT(EPOCH FROM date_trunc('hour', created_at AT TIME ZONE $5) AT TIME ZONE $5)::bigint AS bucket_unix, COUNT(*)::bigint AS count FROM users WHERE created_at >= $1 GROUP BY bucket_unix": "SELECT users",
		"SELECT EXTRACT(EPOCH FROM date_trunc('day', upload_time AT TIME ZONE $5) AT TIME ZONE $5)::bigint AS bucket_unix, COUNT(*)::bigint AS total FROM upload_logs l WHERE upload_time >= $1":             "SELECT upload_logs",
		"SELECT extract (epoch from created_at), trim(both ' ' from name) FROM users":                                                                                                                        "SELECT users",
		"SELECT now() FROM generate_series(1, 3)":   "SELECT generate_series",
		"SELECT substring('4242 secret' from 5)":    "SELECT substring",
		"SELECT 'secret@example.test'":              "SELECT",
		"commit":                                    "COMMIT",
		"SELECT * FROM " + strings.Repeat("x", 100): "SELECT " + strings.Repeat("x", 63),
		"": "unknown",
	} {
		if got := statementName(query); got != want {
			t.Errorf("%s\n is called %q, want %q", query, got, want)
		}
	}
}

func bufferedLog(l *statementLog) *bytes.Buffer {
	var out bytes.Buffer
	l.logger = harukiLogger.NewLogger("Database", "INFO", &out)
	return &out
}

// logged returns the lines written since the last call, without their time.
func logged(out *bytes.Buffer) string {
	_, line, _ := strings.Cut(out.String(), "][WARNING][Database] ")
	out.Reset()
	return strings.TrimSuffix(line, "\n")
}

func TestTracerLogsSlowStatementsWithoutParameters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		slow := Tracer("game").(tracer)
		out := bufferedLog(slow.log)
		run := func(took time.Duration, err error) string {
			ctx := slow.TraceQueryStart(t.Context(), nil, pgx.TraceQueryStartData{SQL: `SELECT a FROM "suite" WHERE id = $1`, Args: []any{"secret-parameter"}})
			time.Sleep(took)
			slow.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: err})
			return logged(out)
		}
		if got := run(Threshold-time.Millisecond, nil); got != "" {
			t.Errorf("a fast statement is logged: %s", got)
		}
		if got, want := run(Threshold, nil), `slow statement database=game statement="SELECT suite" duration=500ms failed=false`; got != want {
			t.Errorf("logged %q, want %q", got, want)
		}
		if got, want := run(2*time.Second, errors.New("Key (email)=(secret) exists")), `slow statement database=game statement="SELECT suite" duration=2s failed=true`; got != want {
			t.Errorf("logged %q, want %q", got, want)
		}
	})
}

// fakeConn is a connection on which everything takes a time of its own.
type fakeConn struct {
	pqConn
	statement, row time.Duration
	err            error
}

func (c *fakeConn) Connect(context.Context) (driver.Conn, error) { return c, nil }
func (c *fakeConn) Driver() driver.Driver                        { return nil }
func (c *fakeConn) Close() error                                 { return nil }
func (c *fakeConn) ResetSession(context.Context) error           { return nil }
func (c *fakeConn) IsValid() bool                                { return true }
func (c *fakeConn) CheckNamedValue(*driver.NamedValue) error     { return nil }
func (c *fakeConn) Rollback() error                              { return nil }
func (c *fakeConn) Commit() error                                { time.Sleep(c.statement); return c.err }

func (c *fakeConn) BeginTx(context.Context, driver.TxOptions) (driver.Tx, error) { return c, nil }

func (c *fakeConn) ExecContext(context.Context, string, []driver.NamedValue) (driver.Result, error) {
	time.Sleep(c.statement)
	return driver.RowsAffected(1), c.err
}

func (c *fakeConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	time.Sleep(c.statement)
	if c.err != nil {
		return nil, c.err
	}
	return &fakeRows{conn: c}, nil
}

type fakeRows struct {
	pqRows
	conn *fakeConn
	read int
}

func (r *fakeRows) Columns() []string      { return []string{"id"} }
func (r *fakeRows) HasNextResultSet() bool { return false }
func (r *fakeRows) Close() error           { return nil }
func (r *fakeRows) Next(dest []driver.Value) error {
	time.Sleep(r.conn.row)
	if r.read == 3 {
		return io.EOF
	}
	r.read++
	dest[0] = int64(r.read)
	return nil
}

func TestConnectorLogsSlowStatementsWithoutParameters(t *testing.T) {
	exec := func(ctx context.Context, db *sql.DB) error {
		_, err := db.ExecContext(ctx, `UPDATE "users" SET name = $1`, "secret-parameter")
		return err
	}
	query := func(ctx context.Context, db *sql.DB) error {
		rows, err := db.QueryContext(ctx, `SELECT id FROM "users" WHERE name = $1`, "secret-parameter")
		if err != nil {
			return err
		}
		defer rows.Close()
		read := 0
		for ; rows.Next(); read++ {
			time.Sleep(time.Minute) // the time of the caller is not the statement's
		}
		if read != 3 {
			return errors.New("rows are missing")
		}
		return rows.Err()
	}
	commit := func(ctx context.Context, db *sql.DB) error {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	failure := errors.New("Key (email)=(secret) exists")
	for name, tc := range map[string]struct {
		conn fakeConn
		run  func(context.Context, *sql.DB) error
		want string
	}{
		"fast exec":     {fakeConn{statement: 499 * time.Millisecond}, exec, ""},
		"slow exec":     {fakeConn{statement: 750 * time.Millisecond}, exec, `slow statement database=toolbox statement="UPDATE users" duration=750ms failed=false`},
		"failed exec":   {fakeConn{statement: time.Second, err: failure}, exec, `slow statement database=toolbox statement="UPDATE users" duration=1s failed=true`},
		"fast query":    {fakeConn{statement: 100 * time.Millisecond, row: 90 * time.Millisecond}, query, ""},
		"slow query":    {fakeConn{statement: 700 * time.Millisecond}, query, `slow statement database=toolbox statement="SELECT users" duration=700ms failed=false`},
		"slow rows":     {fakeConn{row: 200 * time.Millisecond}, query, `slow statement database=toolbox statement="SELECT users" duration=800ms failed=false`},
		"failed query":  {fakeConn{statement: time.Second, err: failure}, query, `slow statement database=toolbox statement="SELECT users" duration=1s failed=true`},
		"slow commit":   {fakeConn{statement: 600 * time.Millisecond}, commit, `slow statement database=toolbox statement="COMMIT" duration=600ms failed=false`},
		"failed commit": {fakeConn{statement: time.Second, err: failure}, commit, `slow statement database=toolbox statement="COMMIT" duration=1s failed=true`},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				slow := Connector("toolbox", &tc.conn).(*connector)
				out := bufferedLog(slow.log)
				db := sql.OpenDB(slow)
				defer db.Close()
				if err := tc.run(t.Context(), db); !errors.Is(err, tc.conn.err) {
					t.Errorf("error %v, want %v", err, tc.conn.err)
				}
				if got := logged(out); got != tc.want {
					t.Errorf("logged %q, want %q", got, tc.want)
				}
			})
		})
	}
}
