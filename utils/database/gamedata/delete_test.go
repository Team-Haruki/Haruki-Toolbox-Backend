package gamedata

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/catalog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type deletionTx struct {
	pgx.Tx
	steps  []string
	failAt int
}

func (tx *deletionTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	tx.steps = append(tx.steps, fmt.Sprint(sql, args))
	if len(tx.steps) == tx.failAt {
		return pgconn.CommandTag{}, errors.New("fixture database failure")
	}
	return pgconn.NewCommandTag("DELETE 1"), nil
}

func (tx *deletionTx) Rollback(context.Context) error {
	tx.steps = append(tx.steps, "rollback")
	return nil
}

func TestDeletionNamesTheIDAndTheServerOfEachAccount(t *testing.T) {
	const suite, mysekai = `DELETE FROM "game_suite" WHERE "user_id" = $1 AND "server" = $2`, `DELETE FROM "game_mysekai" WHERE "user_id" = $1 AND "server" = $2`
	run := func(tx *deletionTx, accounts ...Account) (*Deletion, error) {
		return beginDeletion(t.Context(), func(context.Context) (pgx.Tx, error) { return tx, nil }, accounts)
	}
	tx := &deletionTx{}
	d, err := run(tx, Account{"jp", 42}, Account{"cn", 7})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{suite + "[42 1]", mysekai + "[42 1]", suite + "[7 5]", mysekai + "[7 5]"}; !slices.Equal(tx.steps, want) {
		t.Fatalf("statements = %q", tx.steps)
	}
	if s, m := d.Removed(); s != 2 || m != 2 {
		t.Fatalf("removed = %d, %d", s, m)
	}

	// A server that nobody knows must not become the reserved code of the rows
	// without one.
	tx = &deletionTx{}
	if _, err := run(tx, Account{"", 42}); err == nil || !slices.Equal(tx.steps, []string{"rollback"}) {
		t.Fatalf("no server: %v, %q", err, tx.steps)
	}
	tx = &deletionTx{failAt: 2}
	if _, err := run(tx, Account{"jp", 42}, Account{"cn", 7}); err == nil || len(tx.steps) != 3 || tx.steps[2] != "rollback" {
		t.Fatalf("failed statement: %v, %q", err, tx.steps)
	}
}

func TestDeletionLeavesOtherAccountsAlone(t *testing.T) {
	dsn := pgtest.Schema(t, "GAMEDATA_WRITE_TEST_PG")
	ctx := t.Context()
	pool, err := NewPool(ctx, PoolConfig{URL: dsn, MaxConns: 4})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	if _, err := EnsureSchema(ctx, pool, true, catalog.Suite(), catalog.Mysekai()); err != nil {
		t.Fatal(err)
	}
	service := NewService(pool)
	accounts := []Account{{"jp", 42}, {"en", 42}, {"", 42}, {"jp", 43}}
	for _, account := range accounts {
		mustWrite(t, service.Suite(), ctx, account.UserID, account.Server, map[string]any{"upload_time": 1}, WriteSuite)
		mustWrite(t, service.Mysekai(), ctx, account.UserID, account.Server, map[string]any{"upload_time": 1}, WriteMysekai)
	}
	stored := func() (left []Account) {
		t.Helper()
		for _, account := range accounts {
			for _, store := range []*Store{service.Suite(), service.Mysekai()} {
				if _, err := store.Fetch(ctx, account.UserID, account.Server, nil); err == nil {
					left = append(left, account)
				} else if !errors.Is(err, ErrNoRow) {
					t.Fatal(err)
				}
			}
		}
		return left
	}
	begin := func() *Deletion {
		t.Helper()
		// Nothing is stored for the second one.
		d, err := service.BeginDeletion(ctx, []Account{{"jp", 42}, {"tw", 42}})
		if err != nil {
			t.Fatal(err)
		}
		if suite, mysekai := d.Removed(); suite != 1 || mysekai != 1 {
			t.Fatalf("removed = %d, %d", suite, mysekai)
		}
		return d
	}

	begin().Rollback(ctx)
	if left := stored(); len(left) != 8 {
		t.Fatalf("a deletion that was given up left %v", left)
	}
	d := begin()
	if err := d.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	d.Rollback(ctx)
	if left := stored(); !slices.Equal(left, []Account{{"en", 42}, {"en", 42}, {"", 42}, {"", 42}, {"jp", 43}, {"jp", 43}}) {
		t.Fatalf("left = %v", left)
	}
}
