package oauth2

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgadvisory"
)

const (
	hydraGrantPurgeTimeout = 15 * time.Second
	hydraGrantListTimeout  = 10 * time.Second
)

// callHydraGrantStore returns when the call does, or when time runs out. The context
// alone does not ensure that: lib/pq then asks the server to cancel and goes on waiting
// for its answer, so a store that went silent would hold the caller, and the client's
// exclusive lock with it, until TCP gives up. A call left behind ends together with its
// connection; the small pool bounds how many there can be. Whether it still took effect
// is unknown, so the caller has to treat it as failed.
func callHydraGrantStore[T any](ctx context.Context, timeout time.Duration, call func(context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type outcome struct {
		value T
		err   error
	}
	done := make(chan outcome, 1)
	go func() {
		var result outcome
		result.err = harukiBackground.GuardErr("hydra grant store call", func() (err error) {
			result.value, err = call(ctx)
			return err
		})
		done <- result
	}()
	select {
	case result := <-done:
		return result.value, result.err
	case <-ctx.Done():
		var none T
		return none, fmt.Errorf("hydra grant store did not answer: %w", ctx.Err())
	}
}

// NewHydraClientGrantLocker serializes client lifecycle changes with token grants.
func NewHydraClientGrantLocker(db *sql.DB) func(context.Context, string, bool) (func(), error) {
	return func(ctx context.Context, clientID string, exclusive bool) (func(), error) {
		query := `SELECT pg_advisory_xact_lock_shared(hashtextextended($1, 618703))`
		if exclusive {
			query = `SELECT pg_advisory_xact_lock(hashtextextended($1, 618703))`
		}
		waitCtx, cancelWait := context.WithTimeout(ctx, 3*time.Second)
		defer cancelWait()
		return pgadvisory.Lock(waitCtx, db, query, clientID)
	}
}

// hydraClientNetwork fails for a client the store does not know, for example in a
// database that is not the one Hydra uses. Its grants there say nothing about it.
func hydraClientNetwork(ctx context.Context, db *sql.DB, clientID string) (string, error) {
	var network string
	if err := db.QueryRowContext(ctx, `SELECT (SELECT nid FROM hydra_client WHERE id = $1)::text`, clientID).Scan(&network); err != nil {
		return "", fmt.Errorf("resolve Hydra client network: %w", err)
	}
	return network, nil
}

// NewHydraRefreshGrantPurger deletes a client's refresh grants.
// Hydra's admin token DELETE covers access tokens only. Both supported Hydra
// versions store refresh grants by client ID and network in this relation.
// Use a separate database role scoped to this operation.
func NewHydraRefreshGrantPurger(db *sql.DB) func(context.Context, string) error {
	return func(ctx context.Context, clientID string) error {
		if strings.TrimSpace(clientID) == "" {
			return fmt.Errorf("missing Hydra client ID")
		}
		network, err := hydraClientNetwork(ctx, db, clientID)
		if err != nil {
			return err
		}
		_, err = db.ExecContext(ctx, `DELETE FROM hydra_oauth2_refresh WHERE client_id = $1 AND nid = $2::uuid`, clientID, network)
		return err
	}
}

// NewHydraGrantSubjectLister lists the subjects that hold grants of a client. The
// conditions are the ones Hydra itself uses to revoke by subject and client, so the
// list has no gaps: it includes grants that Hydra's consent list omits (a skipped
// consent, a remembered one past its remember_for) and subjects without a Toolbox
// account. Do not add a limit or an expiry condition here.
func NewHydraGrantSubjectLister(db *sql.DB) func(context.Context, string) ([]string, error) {
	return func(ctx context.Context, clientID string) ([]string, error) {
		network, err := hydraClientNetwork(ctx, db, clientID)
		if err != nil {
			return nil, err
		}
		rows, err := db.QueryContext(ctx, `
SELECT DISTINCT subject
FROM hydra_oauth2_flow
WHERE client_id = $1
  AND nid = $2::uuid
  AND consent_challenge_id IS NOT NULL
  AND subject <> ''
ORDER BY subject`, clientID, network)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var subjects []string
		for rows.Next() {
			var subject string
			if err := rows.Scan(&subject); err != nil {
				return nil, err
			}
			subjects = append(subjects, subject)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		return subjects, nil
	}
}
