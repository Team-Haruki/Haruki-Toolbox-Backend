package uploadtrace

import (
	"context"
	"database/sql"
	"sync"
	"testing"
	"time"

	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"

	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/lib/pq"
)

// open returns a database with the user alice. Every change of a row of
// upload_traces is counted in its table changes.
func open(t *testing.T) (*postgresql.Client, *sql.DB) {
	t.Helper()
	db, err := sql.Open("postgres", pgtest.Schema(t, "ADMIN_AGENT_TEST_PG"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	client := postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", db)))
	if err := client.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	client.User.Create().SetID("alice").SetName("alice").SetEmail("alice@example.test").ExecX(t.Context())
	if _, err := db.ExecContext(t.Context(), `
		CREATE TABLE changes (at timestamptz);
		CREATE FUNCTION count_change() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN INSERT INTO changes VALUES (now()); RETURN NULL; END $$;
		CREATE TRIGGER count_change AFTER INSERT OR UPDATE ON upload_traces FOR EACH ROW EXECUTE FUNCTION count_change()`); err != nil {
		t.Fatal(err)
	}
	return client, db
}

func changes(t *testing.T, db *sql.DB) (count int) {
	t.Helper()
	if err := db.QueryRowContext(t.Context(), "SELECT count(*) FROM changes").Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count
}

func TestAStepIsNotedOnceInAnInterval(t *testing.T) {
	client, db := open(t)
	recorder := NewRecorder(client, harukiBackground.InlineRunner{})
	begun := time.Now().Truncate(time.Microsecond)
	for range 3 {
		recorder.Reached("alice", ScriptFetched)
	}
	recorder.Reached("alice", ManualArrived)
	recorder.Reached("nobody", ScriptFetched)
	recorder.Reached("", ScriptFetched)
	if rows := client.UploadTrace.Query().AllX(t.Context()); len(rows) != 2 || rows[0].Step != ScriptFetched || rows[0].LastAt.Before(begun) || changes(t, db) != 2 {
		t.Fatalf("%d changes, rows = %v", changes(t, db), rows)
	}

	client.UploadTrace.Update().SetLastAt(begun.Add(-Interval - time.Second)).ExecX(t.Context())
	before := changes(t, db)
	recorder.Reached("alice", ScriptFetched)
	rows := client.UploadTrace.Query().Order(postgresql.Asc("step")).AllX(t.Context())
	if len(rows) != 2 || rows[1].Step != ScriptFetched || rows[1].LastAt.Before(begun) || !rows[0].LastAt.Before(begun) || changes(t, db) != before+1 {
		t.Fatalf("%d changes after an interval, rows = %v", changes(t, db)-before, rows)
	}

	client.User.DeleteOneID("alice").ExecX(t.Context())
	if left := client.UploadTrace.Query().CountX(t.Context()); left != 0 {
		t.Fatalf("%d rows of a deleted user are left", left)
	}
	NewRecorder(nil, harukiBackground.InlineRunner{}).Reached("alice", ScriptFetched)
	NewRecorder(client, nil).Reached("alice", ScriptFetched)
}

// The requests of one upload come in at the same time, and to several instances.
func TestRacingStepsAreWrittenOnce(t *testing.T) {
	client, db := open(t)
	race := func() {
		t.Helper()
		start := make(chan struct{})
		var group sync.WaitGroup
		for range 12 {
			recorder := NewRecorder(client, harukiBackground.InlineRunner{})
			group.Go(func() {
				<-start
				recorder.Reached("alice", IOSScriptArrived)
			})
		}
		close(start)
		group.Wait()
	}
	for round := 1; round <= 20; round++ {
		if race(); changes(t, db) != round {
			t.Fatalf("round %d: %d changes", round, changes(t, db))
		}
		// Without the trigger, which would count this as well.
		if _, err := db.ExecContext(t.Context(), `
			ALTER TABLE upload_traces DISABLE TRIGGER count_change;
			UPDATE upload_traces SET last_at = last_at - interval '11 minutes';
			ALTER TABLE upload_traces ENABLE TRIGGER count_change`); err != nil {
			t.Fatal(err)
		}
	}
}

func TestADatabaseThatHangsIsNotWaitedFor(t *testing.T) {
	client, db := open(t)
	tasks := harukiBackground.NewTaskGroup(nil)
	recorder := NewRecorder(client, tasks)
	lock, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	if _, err := lock.ExecContext(t.Context(), "LOCK TABLE upload_traces IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	begun := time.Now()
	for range 100 {
		recorder.Reached("alice", ScriptFetched)
	}
	if took, active := time.Since(begun), tasks.Active(); took > time.Second || active != maxWrites {
		t.Fatalf("100 calls took %s and keep %d writes going", took, active)
	}
	// Each write gives up by itself, while the database still hangs.
	for deadline := begun.Add(writeTimeout + 5*time.Second); tasks.Active() != 0; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d writes still wait", tasks.Active())
		}
	}
	if err := lock.Rollback(); err != nil {
		t.Fatal(err)
	}
	recorder.Reached("alice", ScriptFetched)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if err := tasks.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	if count := client.UploadTrace.Query().CountX(t.Context()); count != 1 {
		t.Fatalf("%d rows once the database answers again", count)
	}

	// Nothing starts any more, and nothing stays reserved.
	for range 2 * maxWrites {
		recorder.Reached("alice", ManualArrived)
	}
	if count := client.UploadTrace.Query().CountX(t.Context()); count != 1 || len(recorder.writes) != 0 {
		t.Fatalf("%d rows after the end, %d places taken", count, len(recorder.writes))
	}
}
