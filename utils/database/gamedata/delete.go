package gamedata

import (
	"context"
	"errors"
	"fmt"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/catalog"

	"github.com/jackc/pgx/v5"
)

// Account is one game account: the same user ID on another server is another one.
type Account struct {
	Server string
	UserID int64
}

// Deletion is a deletion that has run but is not committed. The rows are locked
// until Commit or Rollback, and reads still find them.
type Deletion struct {
	tx             pgx.Tx
	suite, mysekai int64
}

// BeginDeletion deletes everything stored for the accounts and leaves it to the
// caller to commit that.
func (s *Service) BeginDeletion(ctx context.Context, accounts []Account) (*Deletion, error) {
	if s == nil || s.pool == nil || s.pool.Pool == nil {
		return nil, errors.New("gamedata: nil store")
	}
	return beginDeletion(ctx, s.pool.Begin, accounts)
}

func beginDeletion(ctx context.Context, begin func(context.Context) (pgx.Tx, error), accounts []Account) (_ *Deletion, err error) {
	tx, err := begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("gamedata: begin deletion: %w", err)
	}
	d := &Deletion{tx: tx}
	defer func() {
		if err != nil {
			d.Rollback(ctx)
		}
	}()
	for _, account := range accounts {
		code, ok := catalog.ServerCode(account.Server)
		if !ok {
			return nil, fmt.Errorf("gamedata: unknown server %q", account.Server)
		}
		for _, table := range []struct {
			cat     *catalog.Catalog
			deleted *int64
		}{{catalog.Suite(), &d.suite}, {catalog.Mysekai(), &d.mysekai}} {
			tag, err := tx.Exec(ctx, fmt.Sprintf("DELETE FROM %s WHERE %s = $1 AND %s = $2",
				catalog.QuoteIdent(table.cat.Table), catalog.QuoteIdent(catalog.ColUserID), catalog.QuoteIdent(catalog.ColServer)),
				account.UserID, code)
			if err != nil {
				return nil, fmt.Errorf("gamedata: delete from %s: %w", table.cat.Table, err)
			}
			*table.deleted += tag.RowsAffected()
		}
	}
	return d, nil
}

// Removed counts the rows that Commit removes.
func (d *Deletion) Removed() (suite, mysekai int64) { return d.suite, d.mysekai }

// Commit makes the deletion final.
func (d *Deletion) Commit(ctx context.Context) error { return d.tx.Commit(ctx) }

// Rollback keeps the rows. After Commit it does nothing.
func (d *Deletion) Rollback(ctx context.Context) {
	_ = d.tx.Rollback(context.WithoutCancel(ctx))
}
