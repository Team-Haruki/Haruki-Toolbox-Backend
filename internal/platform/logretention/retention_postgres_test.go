package logretention

import (
	"context"
	"crypto/rand"
	"database/sql"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgadvisory"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"

	_ "github.com/lib/pq"
)

// newPostgres returns a client for the Toolbox tables in a schema of their own,
// so that no other row in the database can be deleted.
func newPostgres(t *testing.T) *postgresql.Client {
	t.Helper()
	dsn, err := url.Parse(os.Getenv("HARUKI_TEST_UPLOAD_ANALYTICS_DSN"))
	if err != nil {
		t.Fatal("HARUKI_TEST_UPLOAD_ANALYTICS_DSN is not a PostgreSQL URL")
	}
	if dsn.Host == "" {
		t.Skip("set HARUKI_TEST_UPLOAD_ANALYTICS_DSN to the URL of a disposable PostgreSQL database")
	}
	name := "haruki_test_" + strings.ToLower(rand.Text())
	query := dsn.Query()
	query.Set("search_path", name)
	dsn.RawQuery = query.Encode()
	db, err := sql.Open("postgres", dsn.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "CREATE SCHEMA "+name); err != nil {
		t.Fatal(err)
	}
	client := postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", db)))
	t.Cleanup(func() {
		if _, err := db.Exec("DROP SCHEMA " + name + " CASCADE"); err != nil {
			t.Error(err)
		}
		_ = client.Close()
	})
	if err := client.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	return client
}

func TestPostgresRunDeletesWhatIsOlderThanItsPeriod(t *testing.T) {
	checkDefaultPeriods(t, newPostgres(t))
}

// Once the old rows are gone, the expired rows of an upload action are the last
// ones before the end of the period, behind all other actions that are kept for
// longer. The statistics do not show that.
func TestPostgresFindsExpiredUploadActionsThroughTheirIndex(t *testing.T) {
	db := newPostgres(t).PostgresSQLDB()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO system_logs (action, actor_type, result, event_time)
SELECT CASE WHEN age < 91 THEN 'user.upload.manual' ELSE 'user.login' END, 'user', 'success', $1::timestamptz - age * interval '1 day'
FROM (SELECT i / 100.0 AS age FROM generate_series(0, 36500) i) ages`, testNow); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "ANALYZE system_logs"); err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(t.Context(), "EXPLAIN "+expiredSystemLogsSQL, "user.upload.manual", time.Time{}, daysAgo(90), batchRows)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan.WriteString(line + "\n")
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plan.String(), "systemlog_action_event_time") || strings.Contains(plan.String(), "Filter") {
		t.Fatalf("the query does not walk the index on action and event_time:\n%s", &plan)
	}
}

func TestPostgresOneInstanceRunsAtATime(t *testing.T) {
	db := newPostgres(t)
	addUploadLog(t, db, daysAgo(200))
	_, release, err := pgadvisory.TrySession(t.Context(), db.PostgresSQLDB(), lockSQL, lockKey)
	if err != nil {
		t.Fatal(err)
	}
	j, log := newTestJob(db, harukiConfig.DefaultLogRetention())
	j.run(t.Context(), testNow)
	wantLogLines(t, log, "log retention skipped: another instance is running it")
	wantRemaining(t, db, "upload_logs "+age(daysAgo(200)))

	release()
	log.Reset()
	// The server ends the released session a moment later.
	for deadline := time.Now().Add(10 * time.Second); db.UploadLog.Query().ExistX(t.Context()); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no run after the other instance has finished:\n%s", log)
		}
		j.run(t.Context(), testNow)
	}
}

// blockedRun starts a run whose DELETE has to wait for a transaction that has
// locked the row. unblock ends that transaction.
func blockedRun(t *testing.T, ctx context.Context, db *postgresql.Client, j *job) (finished chan struct{}, unblock func()) {
	t.Helper()
	addUploadLog(t, db, daysAgo(200))
	tx, err := db.PostgresSQLDB().BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(), "SELECT id FROM upload_logs FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	finished = make(chan struct{})
	go func() { defer close(finished); j.run(ctx, testNow) }()
	return finished, func() { _ = tx.Rollback() }
}

func waitFor(t *testing.T, finished chan struct{}) {
	t.Helper()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("the run still waits for the blocked statement")
	}
}

func TestPostgresStatementDeadlineEndsTheRun(t *testing.T) {
	db := newPostgres(t)
	j, log := newTestJob(db, harukiConfig.DefaultLogRetention())
	j.statementTimeout = 500 * time.Millisecond
	finished, unblock := blockedRun(t, t.Context(), db, j)
	defer unblock()
	waitFor(t, finished)
	wantLogLines(t, log, "log retention failed, the next run goes on: deleted upload_logs=0 ")

	// The broken connection does not keep the lock.
	unblock()
	for deadline := time.Now().Add(10 * time.Second); db.UploadLog.Query().ExistX(t.Context()); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no later run succeeds:\n%s", log)
		}
		j.run(t.Context(), testNow)
	}
}

func TestPostgresShutdownCancelsTheRunningStatement(t *testing.T) {
	db := newPostgres(t)
	j, log := newTestJob(db, harukiConfig.DefaultLogRetention())
	j.statementTimeout = time.Hour
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished, unblock := blockedRun(t, ctx, db, j)
	defer unblock()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		var waiting bool
		if err := db.PostgresSQLDB().QueryRowContext(t.Context(),
			`SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE 'DELETE FROM "upload_logs"%')`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the DELETE never waited")
		}
	}
	cancel()
	waitFor(t, finished)
	wantLogLines(t, log, "log retention interrupted by the shutdown, the next run goes on: deleted upload_logs=0 ")
}
