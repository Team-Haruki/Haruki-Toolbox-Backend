// Package pgtest gives a test a PostgreSQL schema of its own.
//
// go test runs packages in parallel, and several of them need the same game-data
// tables in a known state. With one schema per test they can all use the same
// database. A database per test would work too, but takes far longer to create.
package pgtest

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// RequireEnv makes a missing DSN fail the test instead of skipping it. CI sets
// it, so that these tests cannot stop running without anyone noticing.
const RequireEnv = "HARUKI_TEST_REQUIRE_PG"

const timeout = 30 * time.Second

// Schema creates an empty schema in the database that the DSN in dsnEnv points
// to and returns a DSN that sees only this schema: unqualified table names
// resolve to it, and nothing outside it is touched. It is dropped when the test
// ends; a test run that is killed leaves its haruki_test_* schema behind. Tables
// must not be named with an explicit schema.
//
// Without a DSN the test is skipped, or fails when RequireEnv is set.
func Schema(t testing.TB, dsnEnv string) string {
	t.Helper()
	base := os.Getenv(dsnEnv)
	if base == "" {
		if os.Getenv(RequireEnv) != "" {
			t.Fatalf("%s is not set, but %s requires the PostgreSQL tests to run", dsnEnv, RequireEnv)
		}
		t.Skipf("set %s to a PostgreSQL database where this test may create a schema", dsnEnv)
	}

	name := "haruki_test_" + strings.ToLower(rand.Text())
	dsn, err := withSearchPath(base, name)
	if err != nil {
		t.Fatalf("%s: %v", dsnEnv, err)
	}
	if err := run(dsn, func(ctx context.Context, conn *pgx.Conn) error {
		// A connection pooler may ignore the search path. The test would then
		// write to whatever tables the database already has.
		var path string
		if err := conn.QueryRow(ctx, "SHOW search_path").Scan(&path); err != nil {
			return err
		}
		if path != name {
			return fmt.Errorf("the server uses search_path %q instead", path)
		}
		_, err := conn.Exec(ctx, "CREATE SCHEMA "+name)
		return err
	}); err != nil {
		t.Fatalf("%s: create test schema %s: %v", dsnEnv, name, err)
	}
	t.Cleanup(func() {
		if err := run(dsn, func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, "DROP SCHEMA "+name+" CASCADE")
			return err
		}); err != nil {
			t.Errorf("%s: drop test schema %s: %v", dsnEnv, name, err)
		}
	})
	return dsn
}

// withSearchPath returns dsn with its search path replaced by schema. pgx and
// lib/pq both send search_path to the server as a run-time parameter.
func withSearchPath(dsn, schema string) (string, error) {
	if !strings.HasPrefix(dsn, "postgres://") && !strings.HasPrefix(dsn, "postgresql://") {
		return dsn + " search_path=" + schema, nil // keyword/value form: the last value wins
	}
	// url.Parse would reject several hosts and socket directories, which PostgreSQL URLs may have.
	rest, rawQuery, _ := strings.Cut(dsn, "?")
	query, err := url.ParseQuery(rawQuery)
	if err != nil {
		return "", errors.New("the DSN has an invalid query") // err could quote a password
	}
	query.Set("search_path", schema)
	return rest + "?" + query.Encode(), nil
}

// run does not use the test's context, which is already canceled in cleanups.
func run(dsn string, do func(context.Context, *pgx.Conn) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dsn) // unlike pgx.Connect, knows the pool_* options
	if err != nil {
		return err
	}
	conn, err := pgx.ConnectConfig(ctx, cfg.ConnConfig)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(ctx) }()
	return do(ctx, conn)
}
