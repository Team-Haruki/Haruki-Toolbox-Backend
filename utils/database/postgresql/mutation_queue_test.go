package postgresql

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync"
	"testing"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
)

// advisoryLocks stands in for PostgreSQL: a transaction holds the keys it asked
// for until it is rolled back.
type advisoryLocks struct {
	mu   sync.Mutex
	held map[string]chan struct{}
}

func (l *advisoryLocks) Connect(context.Context) (driver.Conn, error) {
	return &advisoryConn{locks: l}, nil
}
func (l *advisoryLocks) Driver() driver.Driver { return nil }

type advisoryConn struct {
	locks *advisoryLocks
	mine  []string
}

func (*advisoryConn) Prepare(string) (driver.Stmt, error) { return nil, errors.ErrUnsupported }
func (*advisoryConn) Begin() (driver.Tx, error)           { return nil, errors.ErrUnsupported }
func (c *advisoryConn) Close() error                      { c.rollback(); return nil }

func (c *advisoryConn) rollback() {
	c.locks.mu.Lock()
	defer c.locks.mu.Unlock()
	for _, key := range c.mine {
		close(c.locks.held[key])
		delete(c.locks.held, key)
	}
	c.mine = nil
}

func (c *advisoryConn) ExecContext(ctx context.Context, _ string, args []driver.NamedValue) (driver.Result, error) {
	if len(args) == 0 { // BEGIN or ROLLBACK
		c.rollback()
		return driver.ResultNoRows, nil
	}
	key := args[0].Value.(string)
	for {
		c.locks.mu.Lock()
		busy := c.locks.held[key]
		if busy == nil {
			c.locks.held[key] = make(chan struct{})
			c.mine = append(c.mine, key)
			c.locks.mu.Unlock()
			return driver.ResultNoRows, nil
		}
		c.locks.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func TestWaitersForOneUserTakeNoSharedSlot(t *testing.T) {
	db := sql.OpenDB(&advisoryLocks{held: map[string]chan struct{}{}})
	client := NewClient(Driver(entsql.OpenDB(dialect.Postgres, db)))
	t.Cleanup(func() { _ = client.Close() })
	hold, err := client.LockUserMutations(t.Context(), "busy")
	if err != nil {
		t.Fatal(err)
	}
	waiting := 2 * cap(databaseMutationAdmission)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	results := make(chan error, waiting)
	for range waiting {
		go func() {
			release, err := client.LockUserMutations(ctx, "busy")
			if err == nil {
				release()
			}
			results <- err
		}()
	}
	queued := func() int {
		localMutations.Lock()
		defer localMutations.Unlock()
		if gate := localMutations.gates["user:busy"]; gate != nil {
			return gate.refs
		}
		return 0
	}
	for deadline := time.Now().Add(4 * time.Second); queued() <= waiting && len(databaseMutationAdmission) < cap(databaseMutationAdmission) && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	if slots, conns := len(databaseMutationAdmission), db.Stats().InUse; slots != 1 || conns != 1 {
		t.Errorf("%d waiters for one user use %d slots and %d connections, want those of the holder only", waiting, slots, conns)
	}
	other, err := client.LockUserMutations(t.Context(), "somebody else")
	if err != nil {
		t.Fatalf("another user: %v", err)
	}
	other()
	hold()
	for range waiting {
		// A waiter that did not get its turn within 5 s gives up.
		if err := <-results; err != nil && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("waiter: %v", err)
		}
	}
	if queued() != 0 || len(databaseMutationAdmission) != 0 || db.Stats().InUse != 0 {
		t.Fatalf("%d in the queue, %d slots and %d connections are left behind", queued(), len(databaseMutationAdmission), db.Stats().InUse)
	}
}
