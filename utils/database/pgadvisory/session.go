package pgadvisory

import (
	"context"
	"database/sql"
	"errors"
)

// ErrHeld reports that another session holds the lock.
var ErrHeld = errors.New("the advisory lock is held by another session")

// TrySession opens a session that holds a session-level advisory lock, or
// returns ErrHeld without waiting. statement selects the boolean result of
// pg_try_advisory_lock for its parameter $1.
//
// The returned function ends the session, and that releases the lock, also
// after a canceled statement has broken the connection. Work done on the
// returned connection therefore never outlives the lock.
func TrySession(ctx context.Context, db *sql.DB, statement, key string) (*sql.Conn, func(), error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	var locked bool
	if err := conn.QueryRowContext(ctx, statement, key).Scan(&locked); err != nil {
		discard(conn)
		return nil, nil, err
	}
	if !locked {
		_ = conn.Close()
		return nil, nil, ErrHeld
	}
	return conn, func() { discard(conn) }, nil
}
