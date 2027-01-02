package idp

import (
	"context"
	"sync"
	"time"

	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

const (
	cleanupInterval = time.Hour
	// retryInterval applies while the database does not answer: the tables may
	// still have to be created.
	retryInterval = 30 * time.Second
	passTimeout   = time.Minute
)

// StartMaintenance deletes old rows every hour until ctx ends, and creates the
// tables as soon as the database is there if it was not at the start. The
// returned function waits for it to stop.
func StartMaintenance(ctx context.Context, store *Store, logger *harukiLogger.Logger) func() {
	return startMaintenance(ctx, store, logger, cleanupInterval, retryInterval)
}

func startMaintenance(ctx context.Context, store *Store, logger *harukiLogger.Logger, interval, retry time.Duration) func() {
	if store == nil {
		return func() {}
	}
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			next := interval
			deleted, err := store.maintain(ctx)
			switch {
			case err != nil && ctx.Err() == nil:
				next = retry
				logger.Warnf("Identity state maintenance: %v", err)
			case deleted > 0:
				logger.Infof("Identity state maintenance: deleted %d old row(s)", deleted)
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(next):
			}
		}
	})
	return wg.Wait
}

func (s *Store) maintain(ctx context.Context) (deleted int, err error) {
	defer harukiBackground.RecoverErr("identity state maintenance", &err)
	ctx, cancel := context.WithTimeout(ctx, passTimeout)
	defer cancel()
	if err := s.Migrate(ctx); err != nil {
		return 0, err
	}
	return s.Cleanup(ctx, time.Now())
}
