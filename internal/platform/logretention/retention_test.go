package logretention

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"entgo.io/ent/dialect/sql/schema"
	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	toolboxSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/adminagentrequest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/botsecurityalert"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/migrate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/riskevent"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/uploadlog"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	_ "github.com/mattn/go-sqlite3"
)

var testNow = time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

func newSQLite(t *testing.T) *postgresql.Client {
	t.Helper()
	db := enttest.Open(t, "sqlite3", "file:"+filepath.Join(t.TempDir(), "logs.db")+"?_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newTestJob(db *postgresql.Client, days harukiConfig.LogRetentionConfig) (*job, *bytes.Buffer) {
	var log bytes.Buffer
	j := newJob(db, days, harukiLogger.NewLogger("LogRetentionTest", "INFO", &log))
	j.batchRows, j.minBatchPause = 3, time.Microsecond
	return j, &log
}

// runOnceFree runs the job as soon as the lock is free, and leaves only the
// lines of that run in log. PostgreSQL releases the lock of an earlier run a
// moment after its connection has been closed.
func runOnceFree(ctx context.Context, j *job, log *bytes.Buffer) {
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		log.Reset()
		j.run(ctx, testNow)
		if !strings.Contains(log.String(), "log retention skipped") || time.Now().After(deadline) {
			return
		}
	}
}

func addUploadLog(t *testing.T, db *postgresql.Client, at time.Time) {
	t.Helper()
	if err := db.UploadLog.Create().SetServer("jp").SetDataType("suite").SetUploadMethod("manual").SetSuccess(true).
		SetUploadTime(at).SetErrorMessage(age(at)).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func addSystemLog(t *testing.T, db *postgresql.Client, action string, at time.Time) {
	t.Helper()
	if err := db.SystemLog.Create().SetAction(action).SetEventTime(at).SetTargetID(age(at)).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func addRiskEvent(t *testing.T, db *postgresql.Client, status riskevent.Status, at time.Time) {
	t.Helper()
	if err := db.RiskEvent.Create().SetStatus(status).SetEventTime(at).SetReason(string(status) + " " + age(at)).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func addBotSecurityAlert(t *testing.T, db *postgresql.Client, status botsecurityalert.Status, at time.Time) {
	t.Helper()
	if err := db.BotSecurityAlert.Create().SetKind("handshake").SetSubject("global").SetAlertTime(at).
		SetNode(string(status)).SetStatus(status).SetReason(string(status) + " " + age(at)).Exec(t.Context()); err != nil {
		t.Fatal(err)
	}
}

// addAgentRequests adds a request of a support agent for each of these times.
func addAgentRequests(t *testing.T, db *postgresql.Client, times ...time.Time) {
	t.Helper()
	db.User.Create().SetID("root").SetName("root").SetEmail("root@example.test").ExecX(t.Context())
	for _, at := range times {
		db.AdminAgentRequest.Create().SetUserID("root").SetTokenID("token").SetTokenName("laptop").SetType(adminagentrequest.TypeSetCnMysekaiUpload).
			SetTarget(toolboxSchema.AdminAgentRequestTarget{}).SetTicketIds([]string{}).SetReason(age(at)).SetCreatedAt(at).SetExpiresAt(at).ExecX(t.Context())
	}
}

// age names a row by its age, so that a test can say which rows are left.
func age(at time.Time) string { return testNow.Sub(at).String() }

func daysAgo(days int) time.Time { return testNow.AddDate(0, 0, -days) }

// remaining lists the rows that are left as "<table> <action or status> <age>".
func remaining(t *testing.T, db *postgresql.Client) []string {
	t.Helper()
	var left []string
	for _, row := range db.UploadLog.Query().Order(uploadlog.ByID()).AllX(t.Context()) {
		left = append(left, "upload_logs "+*row.ErrorMessage)
	}
	for _, row := range db.SystemLog.Query().Order(systemlog.ByID()).AllX(t.Context()) {
		left = append(left, "system_logs "+row.Action+" "+*row.TargetID)
	}
	for _, row := range db.RiskEvent.Query().Order(riskevent.ByID()).AllX(t.Context()) {
		left = append(left, "risk_events "+*row.Reason)
	}
	for _, row := range db.BotSecurityAlert.Query().Order(botsecurityalert.ByID()).AllX(t.Context()) {
		left = append(left, "bot_security_alerts "+row.Reason)
	}
	for _, row := range db.AdminAgentRequest.Query().Order(adminagentrequest.ByID()).AllX(t.Context()) {
		left = append(left, "admin_agent_requests "+row.Reason)
	}
	return left
}

func wantRemaining(t *testing.T, db *postgresql.Client, want ...string) {
	t.Helper()
	if got := remaining(t, db); !slices.Equal(got, want) {
		t.Fatalf("remaining rows:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func wantLogLines(t *testing.T, log *bytes.Buffer, lines ...string) {
	t.Helper()
	got := strings.Split(strings.TrimSpace(log.String()), "\n")
	if len(got) != len(lines) {
		t.Fatalf("log:\n%s\nwant %d line(s)", log, len(lines))
	}
	for i, line := range lines {
		if !strings.Contains(got[i], line) {
			t.Fatalf("log line %q misses %q", got[i], line)
		}
	}
}

// fillLogs adds rows on both sides of every default period. The expired rows
// need several batches, and more of them share one time than fit into a batch.
func fillLogs(t *testing.T, db *postgresql.Client) {
	t.Helper()
	second := time.Second
	addUploadLog(t, db, daysAgo(0))
	for range 7 {
		addUploadLog(t, db, daysAgo(200))
	}
	addUploadLog(t, db, daysAgo(180).Add(-second))
	addUploadLog(t, db, daysAgo(180))

	for _, action := range []string{"user.upload.manual", "user.upload.ios_proxy", "user.uploads", "user.ios_upload_code.regenerate", "admin.user.ban"} {
		for i := range 4 {
			addSystemLog(t, db, action, daysAgo(366+i))
		}
		addSystemLog(t, db, action, daysAgo(365))
		addSystemLog(t, db, action, daysAgo(90).Add(-second))
		addSystemLog(t, db, action, daysAgo(90))
	}

	for _, status := range []riskevent.Status{riskevent.StatusOpen, riskevent.StatusResolved} {
		addRiskEvent(t, db, status, daysAgo(365).Add(-second))
		addRiskEvent(t, db, status, daysAgo(365))
	}
	for _, status := range []botsecurityalert.Status{botsecurityalert.StatusOpen, botsecurityalert.StatusResolved} {
		addBotSecurityAlert(t, db, status, daysAgo(365).Add(-second))
		addBotSecurityAlert(t, db, status, daysAgo(365))
	}
	addAgentRequests(t, db, daysAgo(365).Add(-second), daysAgo(365))
}

func checkDefaultPeriods(t *testing.T, db *postgresql.Client) {
	t.Helper()
	fillLogs(t, db)
	j, log := newTestJob(db, harukiConfig.DefaultLogRetention())
	runOnceFree(t.Context(), j, log)

	day90, day90s, day180, day365 := age(daysAgo(90)), age(daysAgo(90).Add(-time.Second)), age(daysAgo(180)), age(daysAgo(365))
	want := []string{"upload_logs 0s", "upload_logs " + day180, "system_logs user.upload.manual " + day90, "system_logs user.upload.ios_proxy " + day90}
	for _, action := range []string{"user.uploads", "user.ios_upload_code.regenerate", "admin.user.ban"} {
		for _, kept := range []string{day365, day90s, day90} {
			want = append(want, "system_logs "+action+" "+kept)
		}
	}
	want = append(want, "risk_events open "+day365, "risk_events resolved "+day365, "bot_security_alerts open "+day365, "bot_security_alerts resolved "+day365, "admin_agent_requests "+day365)
	wantRemaining(t, db, want...)
	wantLogLines(t, log, "log retention completed: deleted upload_logs=8 system_logs_upload=12 system_logs=12 risk_events=2 bot_security_alerts=2 admin_agent_requests=1 duration=")

	// Nothing is left for a second run.
	runOnceFree(t.Context(), j, log)
	wantRemaining(t, db, want...)
	wantLogLines(t, log, "log retention completed: deleted upload_logs=0 system_logs_upload=0 system_logs=0 risk_events=0 bot_security_alerts=0 admin_agent_requests=0 duration=")
}

func TestRunDeletesWhatIsOlderThanItsPeriod(t *testing.T) {
	checkDefaultPeriods(t, newSQLite(t))
}

func TestEachPeriodCanBeSwitchedOff(t *testing.T) {
	old := daysAgo(4000)
	uploads, uploadActions, actions, risks, alerts := "upload_logs "+age(old), "system_logs user.upload.manual "+age(old), "system_logs admin.user.ban "+age(old), "risk_events open "+age(old), "bot_security_alerts open "+age(old)
	for _, test := range []struct {
		days harukiConfig.LogRetentionConfig
		kept []string
	}{
		{harukiConfig.LogRetentionConfig{SystemLogsUploadDays: 1, SystemLogsDays: 1, RiskEventsDays: 1, BotSecurityAlertsDays: 1}, []string{uploads}},
		{harukiConfig.LogRetentionConfig{UploadLogsDays: 1, SystemLogsDays: 1, RiskEventsDays: 1, BotSecurityAlertsDays: 1}, []string{uploadActions}},
		{harukiConfig.LogRetentionConfig{UploadLogsDays: 1, SystemLogsUploadDays: 1, RiskEventsDays: 1, BotSecurityAlertsDays: 1}, []string{actions}},
		{harukiConfig.LogRetentionConfig{UploadLogsDays: 1, SystemLogsUploadDays: 1, SystemLogsDays: 1, BotSecurityAlertsDays: 1}, []string{risks}},
		{harukiConfig.LogRetentionConfig{UploadLogsDays: 1, SystemLogsUploadDays: 1, SystemLogsDays: 1, RiskEventsDays: 1}, []string{alerts}},
		{harukiConfig.LogRetentionConfig{UploadLogsDays: 1}, []string{uploadActions, actions, risks, alerts}},
	} {
		t.Run(fmt.Sprintf("%+v", test.days), func(t *testing.T) {
			db := newSQLite(t)
			addUploadLog(t, db, old)
			addSystemLog(t, db, "user.upload.manual", old)
			addSystemLog(t, db, "admin.user.ban", old)
			addRiskEvent(t, db, riskevent.StatusOpen, old)
			addBotSecurityAlert(t, db, botsecurityalert.StatusOpen, old)
			j, _ := newTestJob(db, test.days)
			j.run(t.Context(), testNow)
			wantRemaining(t, db, test.kept...)
		})
	}
}

func TestRunStopsAtTheShutdown(t *testing.T) {
	db := newSQLite(t)
	for i := range 9 {
		addUploadLog(t, db, daysAgo(400+i))
	}
	j, log := newTestJob(db, harukiConfig.DefaultLogRetention())
	j.minBatchPause = time.Hour
	ctx, cancel := context.WithCancel(t.Context())
	finished := make(chan struct{})
	go func() { defer close(finished); j.run(ctx, testNow) }()
	for deadline := time.Now().Add(10 * time.Second); db.UploadLog.Query().CountX(t.Context()) != 6; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the first batch was not deleted")
		}
	}
	cancel()
	select {
	case <-finished:
	case <-time.After(10 * time.Second):
		t.Fatal("the run went on after the shutdown")
	}
	if left := db.UploadLog.Query().CountX(t.Context()); left != 6 {
		t.Fatalf("%d rows left, want 6 after one batch of 3", left)
	}
	wantLogLines(t, log, "log retention interrupted by the shutdown, the next run goes on: deleted upload_logs=3 ")
}

func TestStartRunsPeriodicallyUntilStopped(t *testing.T) {
	db := newSQLite(t)
	j, log := newTestJob(db, harukiConfig.DefaultLogRetention())
	ctx, cancel := context.WithCancel(t.Context())
	wait := j.start(ctx, time.Millisecond, 10*time.Millisecond)
	for round := range 2 {
		addUploadLog(t, db, time.Now().AddDate(0, 0, -181))
		for deadline := time.Now().Add(10 * time.Second); db.UploadLog.Query().ExistX(t.Context()); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatalf("round %d: the expired row is still there", round)
			}
		}
	}
	cancel()
	wait()
	for _, want := range []string{"log retention enabled, first run in 1ms, days kept (0 = forever): upload_logs=180 system_logs_upload=90 system_logs=365 risk_events=365 bot_security_alerts=365", "deleted upload_logs=1 "} {
		if !strings.Contains(log.String(), want) {
			t.Fatalf("log misses %q:\n%s", want, log)
		}
	}
}

func TestStartWithEverythingSwitchedOff(t *testing.T) {
	db := newSQLite(t)
	addUploadLog(t, db, daysAgo(4000))
	j, log := newTestJob(db, harukiConfig.LogRetentionConfig{})
	j.start(t.Context(), 0, time.Millisecond)()
	if db.UploadLog.Query().CountX(t.Context()) != 1 {
		t.Fatal("a row was deleted")
	}
	wantLogLines(t, log, "log retention is switched off")
}

// The job relies on an index in the order of the time for every query.
func TestLogTablesKeepTheIndexesOfTheJob(t *testing.T) {
	for table, want := range map[*schema.Table][]string{
		migrate.UploadLogsTable:         {uploadlog.FieldUploadTime},
		migrate.SystemLogsTable:         {systemlog.FieldAction, systemlog.FieldEventTime},
		migrate.RiskEventsTable:         {riskevent.FieldEventTime},
		migrate.BotSecurityAlertsTable:  {botsecurityalert.FieldAlertTime},
		migrate.AdminAgentRequestsTable: {adminagentrequest.FieldCreatedAt},
	} {
		if !slices.ContainsFunc(table.Indexes, func(index *schema.Index) bool {
			return slices.EqualFunc(index.Columns, want, func(column *schema.Column, name string) bool { return column.Name == name })
		}) {
			t.Errorf("%s has no index on %v", table.Name, want)
		}
	}
}
