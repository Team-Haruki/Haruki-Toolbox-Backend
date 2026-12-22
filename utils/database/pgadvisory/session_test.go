package pgadvisory

import (
	"context"
	"errors"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

const tryLock = "SELECT try_lock($1)"

func TestTrySessionEndsTheSessionThatHoldsTheLock(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("SELECT try_lock").WithArgs("key").WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(true))
	mock.ExpectExec("work").WillReturnResult(sqlmock.NewResult(0, 1))
	ctx, cancel := context.WithCancel(t.Context())
	conn, closeSession, err := TrySession(ctx, db, tryLock, "key")
	if err != nil {
		t.Fatal(err)
	}
	cancel() // only the acquisition depends on it
	if _, err := conn.ExecContext(t.Context(), "work"); err != nil {
		t.Fatal(err)
	}
	mock.ExpectClose()
	closeSession()
	closeSession()
	// Back in the pool, the connection would go on holding the lock.
	if open := db.Stats().OpenConnections; open != 0 {
		t.Fatalf("%d connection(s) left open", open)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestTrySessionDoesNotWaitForTheLock(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("SELECT try_lock").WithArgs("key").WillReturnRows(sqlmock.NewRows([]string{"locked"}).AddRow(false))
	if conn, closeSession, err := TrySession(t.Context(), db, tryLock, "key"); !errors.Is(err, ErrHeld) || conn != nil || closeSession != nil {
		t.Fatalf("TrySession error = %v, want ErrHeld", err)
	}
	if stats := db.Stats(); stats.InUse != 0 || stats.Idle != 1 {
		t.Fatalf("the unused connection was not returned: %+v", stats)
	}

	failure := errors.New("lost")
	mock.ExpectQuery("SELECT try_lock").WillReturnError(failure)
	mock.ExpectClose()
	if _, _, err := TrySession(t.Context(), db, tryLock, "key"); !errors.Is(err, failure) {
		t.Fatalf("TrySession error = %v, want %v", err, failure)
	}
	// The statement may have taken the lock before the answer got lost.
	if open := db.Stats().OpenConnections; open != 0 {
		t.Fatalf("%d connection(s) left open", open)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
