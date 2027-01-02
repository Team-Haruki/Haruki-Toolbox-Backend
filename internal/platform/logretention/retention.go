// Package logretention deletes old rows of the log tables. They grow with every
// upload, sign-in and administrative action, and nothing else shortens them.
package logretention

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgadvisory"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/adminagentrequest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/botsecurityalert"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/riskevent"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/uploadlog"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

const (
	// The first run waits until a new process has settled; a process that keeps
	// restarting never gets to it.
	firstRunDelay = 5 * time.Minute
	runInterval   = 24 * time.Hour

	// The first run on an old database finds years of rows. These values decide
	// how long it takes (3.6 million rows an hour at most) and how little anybody
	// else notices: the job uses one connection and rests for at least four times
	// as long as a batch took, however slow the disk is.
	batchRows     = 1000
	minBatchPause = time.Second
	pausePerWork  = 4

	// A thousand rows can lie on as many pages, which takes seconds on a slow disk
	// with a cold cache. The shutdown does not wait for the deadline.
	statementTimeout = 30 * time.Second

	// uploadActionPrefix marks the system_logs rows that are written for uploads.
	uploadActionPrefix = "user.upload."

	lockSQL = `SELECT pg_try_advisory_lock(hashtextextended($1, 739158))`
	lockKey = "log-retention"

	// The queries for the next batch walk an index from its oldest entry on.
	expiredUploadLogsSQL        = `SELECT id, upload_time FROM upload_logs WHERE upload_time >= $1 AND upload_time < $2 ORDER BY upload_time LIMIT $3`
	expiredRiskEventsSQL        = `SELECT id, event_time FROM risk_events WHERE event_time >= $1 AND event_time < $2 ORDER BY event_time LIMIT $3`
	expiredAgentRequestsSQL     = `SELECT id, created_at FROM admin_agent_requests WHERE created_at >= $1 AND created_at < $2 ORDER BY created_at LIMIT $3`
	expiredBotSecurityAlertsSQL = `SELECT id, alert_time FROM bot_security_alerts WHERE alert_time >= $1 AND alert_time < $2 ORDER BY alert_time LIMIT $3`
	// The bounds are pairs to bind PostgreSQL to the index on both columns. With
	// action = $1 it may take the index on event_time for a frequent action, and
	// then reads all older rows of the other actions before it finds one.
	expiredSystemLogsSQL = `SELECT id, event_time FROM system_logs WHERE (action, event_time) >= ($1, $2) AND (action, event_time) < ($1, $3) ORDER BY action, event_time LIMIT $4`

	// systemLogActionsSQL lists the distinct actions with one index probe each
	// instead of reading the whole table for a DISTINCT.
	systemLogActionsSQL = `WITH RECURSIVE actions(action) AS (
	SELECT min(action) FROM system_logs
	UNION ALL
	SELECT (SELECT min(l.action) FROM system_logs l WHERE l.action > a.action) FROM actions a WHERE a.action IS NOT NULL
)
SELECT action FROM actions WHERE action IS NOT NULL`
)

// Start deletes expired rows once a day until ctx ends. The returned function
// waits for a running pass to stop. Several instances may run it: a pass is
// skipped while another instance has one.
func Start(ctx context.Context, db *postgresql.Client, days harukiConfig.LogRetentionConfig, logger *harukiLogger.Logger) func() {
	return newJob(db, days, logger).start(ctx, firstRunDelay, runInterval)
}

type job struct {
	db     *postgresql.Client
	days   harukiConfig.LogRetentionConfig
	logger *harukiLogger.Logger

	batchRows        int
	minBatchPause    time.Duration
	statementTimeout time.Duration
}

func newJob(db *postgresql.Client, days harukiConfig.LogRetentionConfig, logger *harukiLogger.Logger) *job {
	return &job{db: db, days: days, logger: logger,
		batchRows: batchRows, minBatchPause: minBatchPause, statementTimeout: statementTimeout}
}

func (j *job) start(ctx context.Context, delay, interval time.Duration) func() {
	if j.days == (harukiConfig.LogRetentionConfig{}) {
		j.logger.Infof("log retention is switched off, all log rows are kept")
		return func() {}
	}
	j.logger.Infof("log retention enabled, first run in %s, days kept (0 = forever): upload_logs=%d system_logs_upload=%d system_logs=%d risk_events=%d bot_security_alerts=%d",
		delay, j.days.UploadLogsDays, j.days.SystemLogsUploadDays, j.days.SystemLogsDays, j.days.RiskEventsDays, j.days.BotSecurityAlertsDays)
	var wg sync.WaitGroup
	wg.Go(func() {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-timer.C:
				timer.Reset(interval)
				harukiBackground.Guard("log retention", func() { j.run(ctx, time.Now()) })
			}
		}
	})
	return wg.Wait
}

// deletedRows counts what one run deleted.
type deletedRows struct {
	uploadLogs, systemLogsUpload, systemLogs, riskEvents, botSecurityAlerts, agentRequests int64
}

// run makes one pass and logs one line about it.
func (j *job) run(ctx context.Context, now time.Time) {
	started := time.Now()
	deleted, err := j.sweep(ctx, now)
	if errors.Is(err, pgadvisory.ErrHeld) {
		j.logger.Infof("log retention skipped: another instance is running it")
		return
	}
	summary := fmt.Sprintf("deleted upload_logs=%d system_logs_upload=%d system_logs=%d risk_events=%d bot_security_alerts=%d admin_agent_requests=%d duration=%s",
		deleted.uploadLogs, deleted.systemLogsUpload, deleted.systemLogs, deleted.riskEvents, deleted.botSecurityAlerts, deleted.agentRequests, time.Since(started).Round(time.Millisecond))
	switch {
	case err == nil:
		j.logger.Infof("log retention completed: %s", summary)
	case ctx.Err() != nil:
		j.logger.Infof("log retention interrupted by the shutdown, the next run goes on: %s", summary)
	default:
		j.logger.Warnf("log retention failed, the next run goes on: %s: %v", summary, err)
	}
}

// expiry is one period: the rows that query returns are kept for days.
type expiry struct {
	table   string
	query   string
	args    []any // arguments of query before the time range and the limit
	days    int   // 0 keeps the rows
	deleted *int64
}

func (j *job) sweep(ctx context.Context, now time.Time) (deletedRows, error) {
	var deleted deletedRows
	conn, closeSession, err := j.openSession(ctx)
	if err != nil {
		return deleted, err
	}
	defer closeSession()

	expiries := []expiry{
		{table: uploadlog.Table, query: expiredUploadLogsSQL, days: j.days.UploadLogsDays, deleted: &deleted.uploadLogs},
		{table: riskevent.Table, query: expiredRiskEventsSQL, days: j.days.RiskEventsDays, deleted: &deleted.riskEvents},
		{table: botsecurityalert.Table, query: expiredBotSecurityAlertsSQL, days: j.days.BotSecurityAlertsDays, deleted: &deleted.botSecurityAlerts},
		// What a support agent has proposed goes with the audit entries about it.
		{table: adminagentrequest.Table, query: expiredAgentRequestsSQL, days: j.days.SystemLogsDays, deleted: &deleted.agentRequests},
	}
	if j.days.SystemLogsDays > 0 || j.days.SystemLogsUploadDays > 0 {
		actions, err := j.systemLogActions(ctx, conn)
		if err != nil {
			return deleted, fmt.Errorf("list the actions in %s: %w", systemlog.Table, err)
		}
		// Action by action, because of the two periods: a filter on the prefix
		// would read every row that is kept longer again with each batch.
		for _, action := range actions {
			e := expiry{table: systemlog.Table, query: expiredSystemLogsSQL, args: []any{action}, days: j.days.SystemLogsDays, deleted: &deleted.systemLogs}
			if strings.HasPrefix(action, uploadActionPrefix) {
				e.days, e.deleted = j.days.SystemLogsUploadDays, &deleted.systemLogsUpload
			}
			expiries = append(expiries, e)
		}
	}
	for _, e := range expiries {
		if e.days <= 0 {
			continue
		}
		if err := j.deleteExpired(ctx, conn, e, now.UTC().AddDate(0, 0, -e.days)); err != nil {
			return deleted, fmt.Errorf("delete from %s: %w", e.table, err)
		}
	}
	return deleted, nil
}

// openSession returns the connection that the whole run uses. In PostgreSQL its
// session holds the lock that keeps other instances out.
func (j *job) openSession(ctx context.Context) (*sql.Conn, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, j.statementTimeout)
	defer cancel()
	if db := j.db.PostgresSQLDB(); db != nil {
		return pgadvisory.TrySession(ctx, db, lockSQL, lockKey)
	}
	db := j.db.SQLDB()
	if db == nil {
		return nil, nil, errors.New("log retention requires a SQL connection")
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	return conn, func() { _ = conn.Close() }, nil
}

func (j *job) systemLogActions(ctx context.Context, conn *sql.Conn) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, j.statementTimeout)
	defer cancel()
	rows, err := conn.QueryContext(ctx, systemLogActionsSQL)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var actions []string
	for rows.Next() {
		var action string
		if err := rows.Scan(&action); err != nil {
			return nil, err
		}
		actions = append(actions, action)
	}
	return actions, rows.Err()
}

func (j *job) deleteExpired(ctx context.Context, conn *sql.Conn, e expiry, before time.Time) error {
	// Each batch starts where the last one ended. Starting at the beginning
	// would read all index entries of rows deleted before, for as long as a
	// backup or another old snapshot keeps them alive.
	var from time.Time
	for {
		started := time.Now()
		ids, last, err := j.oldest(ctx, conn, e, from, before)
		if err != nil || len(ids) == 0 {
			return err
		}
		count, err := j.deleteRows(ctx, conn, e.table, ids)
		if err != nil {
			return err
		}
		*e.deleted += count
		if err := pause(ctx, max(j.minBatchPause, pausePerWork*time.Since(started))); err != nil {
			return err
		}
		if len(ids) < j.batchRows {
			return nil
		}
		from = last
	}
}

// oldest returns the ids of the next batch and the time of its last row.
func (j *job) oldest(ctx context.Context, conn *sql.Conn, e expiry, from, before time.Time) ([]any, time.Time, error) {
	ctx, cancel := context.WithTimeout(ctx, j.statementTimeout)
	defer cancel()
	var last time.Time
	rows, err := conn.QueryContext(ctx, e.query, slices.Concat(e.args, []any{from, before, j.batchRows})...)
	if err != nil {
		return nil, last, err
	}
	defer rows.Close()
	ids := make([]any, 0, j.batchRows)
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id, &last); err != nil {
			return nil, last, err
		}
		ids = append(ids, id)
	}
	return ids, last, rows.Err()
}

func (j *job) deleteRows(ctx context.Context, conn *sql.Conn, table string, ids []any) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, j.statementTimeout)
	defer cancel()
	// SQLite, which the tests use, understands the PostgreSQL syntax too.
	query, args := entsql.Dialect(dialect.Postgres).Delete(table).Where(entsql.In("id", ids...)).Query()
	result, err := conn.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func pause(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
