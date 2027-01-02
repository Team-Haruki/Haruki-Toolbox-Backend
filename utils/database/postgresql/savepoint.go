package postgresql

import (
	"context"
	"errors"
	"fmt"
	"time"

	"entgo.io/ent/dialect"
)

// Attempt runs write, which uses tx, in a savepoint. When write fails, what it
// wrote is undone and the rest of the transaction goes on; otherwise PostgreSQL
// would refuse every further statement and the commit. In PostgreSQL each
// statement of write may take as long as limit, which also bounds its wait for a
// lock.
//
// A context that ends during write still ends the transaction, and so does a lost
// connection.
func (tx *Tx) Attempt(ctx context.Context, limit time.Duration, write func() error) error {
	begin, end := "SAVEPOINT attempt", "RELEASE SAVEPOINT attempt"
	if tx.config.driver.Dialect() == dialect.Postgres {
		begin += fmt.Sprintf("; SET LOCAL statement_timeout = %d", max(limit.Milliseconds(), 1))
		end += "; SET LOCAL statement_timeout TO DEFAULT"
	}
	exec := func(statement string) error { return tx.config.driver.Exec(ctx, statement, []any{}, nil) }
	if err := exec(begin); err != nil {
		return err
	}
	if err := write(); err != nil {
		return errors.Join(err, exec("ROLLBACK TO SAVEPOINT attempt"))
	}
	return exec(end)
}
