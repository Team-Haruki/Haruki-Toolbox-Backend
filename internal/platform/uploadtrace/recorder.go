// Package uploadtrace notes when a user last fetched the iOS module or script
// and when a request with data of theirs last came in. Support needs it to tell
// where an upload stops that upload_logs never hears of.
package uploadtrace

import (
	"context"
	"strings"
	"time"

	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	row "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/uploadtrace"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/redact"
)

// Step is something that a user does on the way to an upload.
type Step = row.Step

const (
	ModuleProxyFetched  = row.StepModuleProxyFetched
	ModuleScriptFetched = row.StepModuleScriptFetched
	ScriptFetched       = row.StepScriptFetched
	IOSScriptArrived    = row.StepIosScriptArrived
	HarukiProxyArrived  = row.StepHarukiProxyArrived
	OAuth2Arrived       = row.StepOauth2Arrived
	ManualArrived       = row.StepManualArrived
)

// Interval is how long a noted time stays as it is. An upload of the script
// comes in many requests, and nobody needs to know the minute.
const Interval = 10 * time.Minute

const (
	// maxWrites bounds the connections that a slow database can keep busy.
	maxWrites    = 4
	writeTimeout = 3 * time.Second
)

// reachedSQL writes nothing for a user who does not exist, nor while the noted
// time is recent. The subquery spares most calls the lock on the row; of calls
// at the same time, the condition at the end lets one write.
const reachedSQL = `
INSERT INTO upload_traces (user_id, step, last_at)
SELECT u.id, $2::varchar, $3::timestamptz
  FROM users u
 WHERE u.id = $1
   AND NOT EXISTS (SELECT 1 FROM upload_traces t
                    WHERE t.user_id = u.id AND t.step = $2::varchar AND t.last_at > $4::timestamptz)
    ON CONFLICT (user_id, step) DO UPDATE SET last_at = EXCLUDED.last_at
 WHERE upload_traces.last_at <= $4::timestamptz`

// Recorder notes steps in the background. A nil Recorder notes nothing.
type Recorder struct {
	db     *postgresql.Client
	tasks  harukiBackground.Runner
	writes chan struct{}
}

// NewRecorder returns a Recorder whose writes run on tasks.
func NewRecorder(db *postgresql.Client, tasks harukiBackground.Runner) *Recorder {
	if db == nil || tasks == nil {
		return nil
	}
	return &Recorder{db: db, tasks: tasks, writes: make(chan struct{}, maxWrites)}
}

// Reached notes that the user got to this step now. It returns at once and
// reports nothing: the request it is about must not depend on it. When the
// database does not keep up, the step is dropped.
func (r *Recorder) Reached(userID string, step Step) {
	if r == nil || userID == "" {
		return
	}
	select {
	case r.writes <- struct{}{}:
	default:
		return
	}
	userID = strings.Clone(userID) // it can point into the request
	at := time.Now()
	if !r.tasks.Go("upload trace", func() {
		defer func() { <-r.writes }()
		r.write(userID, step, at)
	}) {
		<-r.writes // the process is ending
	}
}

func (r *Recorder) write(userID string, step Step, at time.Time) {
	db := r.db.PostgresSQLDB()
	if db == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if _, err := db.ExecContext(ctx, reachedSQL, userID, string(step), at, at.Add(-Interval)); err != nil {
		harukiLogger.Warnf("Failed to note a step of an upload: step=%s err=%s", step, redact.Cause(err))
	}
}
