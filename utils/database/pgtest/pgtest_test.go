package pgtest

import (
	"context"
	"database/sql"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	_ "github.com/lib/pq"
)

const testDSNEnv = "GAMEDATA_WRITE_TEST_PG"

// outcome records how Schema ends a test without ending the real one.
type outcome struct {
	testing.TB
	failed, skipped bool
	message         string
}

func (o *outcome) Helper() {}
func (o *outcome) Fatalf(format string, args ...any) {
	o.failed, o.message = true, fmt.Sprintf(format, args...)
	runtime.Goexit()
}
func (o *outcome) Skipf(string, ...any) { o.skipped = true; runtime.Goexit() }

func schemaOutcome(t *testing.T) *outcome {
	o := &outcome{TB: t}
	done := make(chan struct{})
	go func() {
		defer close(done)
		Schema(o, testDSNEnv)
	}()
	<-done
	return o
}

func TestMissingDSNSkipsUnlessRequired(t *testing.T) {
	for _, tc := range []struct {
		name, require   string
		failed, skipped bool
	}{
		{"optional", "", false, true},
		{"required", "1", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(testDSNEnv, "")
			t.Setenv(RequireEnv, tc.require)
			o := schemaOutcome(t)
			if o.failed != tc.failed || o.skipped != tc.skipped {
				t.Fatalf("failed=%v skipped=%v, want failed=%v skipped=%v", o.failed, o.skipped, tc.failed, tc.skipped)
			}
		})
	}
}

// A DSN that is set but does not work is a mistake, so it must not skip the test.
func TestUnusableDSNFailsWithoutShowingThePassword(t *testing.T) {
	for name, dsn := range map[string]string{
		"bad query":   "postgres://u:hunter2@127.0.0.1:1/app?sslmode=%zz",
		"bad port":    "postgres://u:hunter2@127.0.0.1:port/app",
		"unreachable": "postgres://u:hunter2@127.0.0.1:1/app?sslmode=disable",
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(testDSNEnv, dsn)
			o := schemaOutcome(t)
			if !o.failed || o.skipped || !strings.Contains(o.message, testDSNEnv) || strings.Contains(o.message, "hunter2") {
				t.Fatalf("failed=%v skipped=%v message=%q", o.failed, o.skipped, o.message)
			}
		})
	}
}

func TestWithSearchPathChangesNothingElse(t *testing.T) {
	for _, tc := range []struct{ dsn, host string }{
		{"postgres://u:p%40s+s@db.example:6543/app?sslmode=disable", "db.example"},
		{"postgresql://u:p%40s+s@db.example:6543/app?search_path=public&sslmode=disable", "db.example"},
		{"postgres://u:p%40s+s@db.example:6543,db2.example:6544/app?sslmode=disable", "db.example"},
		{"postgres://u:p%40s+s@%2Fvar%2Frun:6543/app?sslmode=disable", "/var/run"},
		{"host=db.example port=6543 user=u password=p@s+s dbname=app search_path=public sslmode=disable", "db.example"},
	} {
		dsn := tc.dsn
		got, err := withSearchPath(dsn, "other")
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := pgx.ParseConfig(got)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.RuntimeParams["search_path"] != "other" || cfg.Database != "app" || cfg.Host != tc.host ||
			cfg.Port != 6543 || cfg.User != "u" || cfg.Password != "p@s+s" || cfg.TLSConfig != nil {
			t.Fatalf("%s became %s", dsn, got)
		}
	}
}

// The game-data pool accepts these options in its DSN; a plain connection does not.
func TestSchemaAcceptsPoolOptions(t *testing.T) {
	dsn, separator := Schema(t, testDSNEnv), " "
	if strings.Contains(dsn, "://") {
		separator = "&"
	}
	t.Setenv(testDSNEnv, dsn+separator+"pool_max_conns=2")
	Schema(t, testDSNEnv)
}

func TestSchemaIsSeparateAndDropped(t *testing.T) {
	var first string
	t.Run("in use", func(t *testing.T) {
		first = Schema(t, testDSNEnv)
		for _, dsn := range []string{first, Schema(t, testDSNEnv)} {
			if err := run(dsn, func(ctx context.Context, conn *pgx.Conn) error {
				_, err := conn.Exec(ctx, "CREATE TABLE same_name (id int)")
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		// The Ent stores use lib/pq.
		db, err := sql.Open("postgres", first)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		if _, err := db.Exec("SELECT id FROM same_name"); err != nil {
			t.Fatalf("lib/pq does not see the schema: %v", err)
		}
	})
	if first == "" {
		t.Skip("no PostgreSQL database")
	}
	if err := run(first, func(ctx context.Context, conn *pgx.Conn) error {
		var schema *string // NULL: nothing on the search path exists
		if err := conn.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
			return err
		}
		if schema != nil {
			t.Errorf("schema %s was not dropped", *schema)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
