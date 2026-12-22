package pgtest

import (
	"context"
	"database/sql"
	"runtime"
	"testing"

	"github.com/jackc/pgx/v5"
	_ "github.com/lib/pq"
)

const testDSNEnv = "GAMEDATA_WRITE_TEST_PG"

// outcome records how Schema ends a test without ending the real one.
type outcome struct {
	testing.TB
	failed, skipped bool
}

func (o *outcome) Helper()               {}
func (o *outcome) Fatalf(string, ...any) { o.failed = true; runtime.Goexit() }
func (o *outcome) Skipf(string, ...any)  { o.skipped = true; runtime.Goexit() }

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
			o := &outcome{TB: t}
			done := make(chan struct{})
			go func() {
				defer close(done)
				Schema(o, testDSNEnv)
			}()
			<-done
			if o.failed != tc.failed || o.skipped != tc.skipped {
				t.Fatalf("failed=%v skipped=%v, want failed=%v skipped=%v", o.failed, o.skipped, tc.failed, tc.skipped)
			}
		})
	}
}

func TestWithSearchPathChangesNothingElse(t *testing.T) {
	for _, dsn := range []string{
		"postgres://u:p%40s+s@db.example:6543/app?sslmode=disable",
		"postgresql://u:p%40s+s@db.example:6543/app?search_path=public&sslmode=disable",
		"host=db.example port=6543 user=u password=p@s+s dbname=app search_path=public sslmode=disable",
	} {
		got, err := withSearchPath(dsn, "other")
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := pgx.ParseConfig(got)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.RuntimeParams["search_path"] != "other" || cfg.Database != "app" || cfg.Host != "db.example" ||
			cfg.Port != 6543 || cfg.User != "u" || cfg.Password != "p@s+s" || cfg.TLSConfig != nil {
			t.Fatalf("%s became %s", dsn, got)
		}
	}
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
