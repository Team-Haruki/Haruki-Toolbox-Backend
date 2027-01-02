package postgresql_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"

	_ "github.com/lib/pq"
	_ "github.com/mattn/go-sqlite3"
)

func newTicket(client *postgresql.TicketClient, id string) *postgresql.TicketCreate {
	return client.Create().SetTicketID(id).SetCreatorUserID("owner").SetSubject(id)
}

func checkAttempt(t *testing.T, db *postgresql.Client) {
	t.Helper()
	tx, err := db.Tx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	newTicket(tx.Ticket, "before").ExecX(t.Context())
	if err := tx.Attempt(t.Context(), time.Second, func() error { return newTicket(tx.Ticket, "kept").Exec(t.Context()) }); err != nil {
		t.Fatal(err)
	}
	refused := errors.New("refused")
	if err := tx.Attempt(t.Context(), time.Second, func() error {
		newTicket(tx.Ticket, "undone").ExecX(t.Context())
		return refused
	}); !errors.Is(err, refused) {
		t.Errorf("Attempt = %v, want the error of the function", err)
	}
	// The ID is taken, which ends a transaction of PostgreSQL otherwise.
	if err := tx.Attempt(t.Context(), time.Second, func() error { return newTicket(tx.Ticket, "before").Exec(t.Context()) }); !postgresql.IsConstraintError(err) {
		t.Errorf("Attempt = %v, want a constraint error", err)
	}
	newTicket(tx.Ticket, "later").ExecX(t.Context())
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if ids := db.Ticket.Query().Order(ticket.ByID()).Select(ticket.FieldTicketID).StringsX(t.Context()); strings.Join(ids, " ") != "before kept later" {
		t.Errorf("tickets %v", ids)
	}
}

func TestAttemptInSQLite(t *testing.T) {
	checkAttempt(t, enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1"))
}

func TestPostgresAttempt(t *testing.T) {
	db, err := sql.Open("postgres", pgtest.Schema(t, "HARUKI_TEST_UPLOAD_ANALYTICS_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	client := postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", db)))
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkAttempt(t, client)

	// A statement that waits for a lock is given up, and only it is.
	blocker, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = blocker.Rollback() }()
	if _, err := blocker.ExecContext(t.Context(), "LOCK TABLE ticket_triages"); err != nil {
		t.Fatal(err)
	}
	tx, err := client.Tx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	timeout := func() string {
		t.Helper()
		value, err := tx.Setting(t.Context(), "statement_timeout")
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	usual := timeout()
	created := newTicket(tx.Ticket, "created").SaveX(t.Context())
	started := time.Now()
	err = tx.Attempt(t.Context(), 200*time.Millisecond, func() error {
		if limited := timeout(); limited != "200ms" {
			t.Errorf("statement_timeout = %s during the attempt", limited)
		}
		return tx.TicketTriage.Create().SetTicketID(created.ID).SetMode("observe").Exec(t.Context())
	})
	if waited := time.Since(started); err == nil || errors.Is(err, context.DeadlineExceeded) || waited > 5*time.Second {
		t.Errorf("Attempt = %v after %s", err, waited)
	}
	if after := timeout(); after != usual {
		t.Errorf("statement_timeout = %s after a failed attempt, %s before", after, usual)
	}
	if err := tx.Attempt(t.Context(), time.Second, func() error { return nil }); err != nil {
		t.Error(err)
	}
	if after := timeout(); after != usual {
		t.Errorf("statement_timeout = %s after an attempt, %s before", after, usual)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if !client.Ticket.Query().Where(ticket.TicketIDEQ("created")).ExistX(t.Context()) {
		t.Error("the ticket is gone")
	}
}
