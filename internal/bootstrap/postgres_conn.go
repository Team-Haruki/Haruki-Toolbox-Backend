package bootstrap

import (
	"context"
	"database/sql/driver"
	"errors"
	"net"
	"sync"
	"time"

	"github.com/lib/pq"
)

// When the context of a query ends, lib/pq asks the server to cancel the query
// and goes on waiting for its answer. A server that has stopped answering keeps
// the request and the connection with it. The connections of this connector stop
// waiting postgresCancelGrace after the context has ended: reads and writes fail
// from then on, and database/sql drops the connection.
const postgresCancelGrace = time.Second

type postgresConnector struct {
	cfg pq.Config
}

func (p postgresConnector) Driver() driver.Driver { return &pq.Driver{} }

func (p postgresConnector) Connect(ctx context.Context) (driver.Conn, error) {
	connector, err := pq.NewConnectorConfig(p.cfg)
	if err != nil {
		return nil, err
	}
	limit := &connLimit{}
	connector.Dialer(limit)
	limit.follow(ctx)
	conn, err := connector.Connect(ctx)
	limit.connected()
	if err != nil {
		return nil, err
	}
	opened, ok := conn.(pqConn)
	if !ok {
		_ = conn.Close()
		return nil, errors.New("the PostgreSQL driver lacks context support")
	}
	return &limitedConn{pqConn: opened, limit: limit}, nil
}

// pqConn is what database/sql uses of a lib/pq connection.
type pqConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.NamedValueChecker
	driver.Pinger
	driver.QueryerContext
	driver.SessionResetter
	driver.Validator
}

type limitedConn struct {
	pqConn
	limit *connLimit
}

// QueryContext leaves the limit in place, since the rows are read later.
func (c *limitedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.limit.follow(ctx)
	return c.pqConn.QueryContext(ctx, query, args)
}

func (c *limitedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	c.limit.follow(ctx)
	return c.pqConn.ExecContext(ctx, query, args)
}

// PrepareContext limits the preparation only. The statement is used later, with
// contexts that do not pass through here.
func (c *limitedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.limit.follow(ctx)
	defer c.limit.follow(context.WithoutCancel(ctx))
	return c.pqConn.PrepareContext(ctx, query)
}

func (c *limitedConn) Ping(ctx context.Context) error {
	c.limit.follow(ctx)
	return c.pqConn.Ping(ctx)
}

func (c *limitedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.limit.follow(ctx)
	tx, err := c.pqConn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &limitedTx{Tx: tx, ctx: ctx, limit: c.limit}, nil
}

// IsValid is called when the connection goes back to the pool.
func (c *limitedConn) IsValid() bool {
	c.limit.follow(context.Background())
	return c.pqConn.IsValid()
}

// limitedTx ends under the context the transaction began with. A rollback after
// that context has ended still gets postgresCancelGrace.
type limitedTx struct {
	driver.Tx
	ctx   context.Context
	limit *connLimit
}

func (t *limitedTx) Commit() error {
	t.limit.follow(t.ctx)
	return t.Tx.Commit()
}

func (t *limitedTx) Rollback() error {
	t.limit.follow(t.ctx)
	return t.Tx.Rollback()
}

// connLimit sets the deadline of one network connection from the context of the
// operation in progress. As the dialer of that connection it learns which one it
// is; lib/pq dials again with it to send cancel requests.
type connLimit struct {
	net.Dialer

	mu      sync.Mutex
	conn    net.Conn
	opened  bool
	stop    func() bool
	current uint64
	expired bool
}

func (l *connLimit) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return l.DialContext(ctx, network, address)
}

func (l *connLimit) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	conn, err := l.Dialer.DialContext(ctx, network, address)
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.opened {
		// The last of several hosts, or of the attempts with and without TLS.
		l.conn = conn
	}
	return conn, nil
}

func (l *connLimit) connected() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.opened = true
}

// follow replaces the context of the previous operation with ctx.
func (l *connLimit) follow(ctx context.Context) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.stop != nil {
		l.stop()
	}
	if l.expired {
		l.expired = false
		_ = l.conn.SetDeadline(time.Time{})
	}
	l.current++
	operation := l.current
	l.stop = context.AfterFunc(ctx, func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.current == operation && l.conn != nil {
			l.expired = true
			_ = l.conn.SetDeadline(time.Now().Add(postgresCancelGrace))
		}
	})
}
