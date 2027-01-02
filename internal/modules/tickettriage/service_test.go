package tickettriage

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/tickettriage"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/alicebob/miniredis/v2"
	goredis "github.com/redis/go-redis/v9"

	_ "github.com/mattn/go-sqlite3"
)

// logBuffer is a log that can be read while it is written.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type fixture struct {
	*Service
	log   *logBuffer
	calls *atomic.Int32
	cache *miniredis.Miniredis
}

func answerWith(content string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, completion(content)) }
}

func openSQLite(t *testing.T) *postgresql.Client {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func setMode(t *testing.T, s *Service, mode runtimeconfig.TicketTriageMode) {
	t.Helper()
	if err := s.settings.Update(t.Context(), runtimeconfig.Update{TicketTriageMode: &mode}); err != nil {
		t.Fatal(err)
	}
}

func newFixture(t *testing.T, db *postgresql.Client, handler http.HandlerFunc) fixture {
	t.Helper()
	cfg, trust, calls := fakeProvider(t, handler)
	cache := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: cache.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = rdb.Close() })
	log := &logBuffer{}
	settings := runtimeconfig.New(runtimeconfig.Snapshot{}, nil)
	s := New(cfg, db, &harukiRedis.HarukiRedisManager{Redis: rdb}, settings, harukiLogger.NewLogger("test", "INFO", log))
	s.model.client.Transport.(*http.Transport).TLSClientConfig = trust
	s.model.pause = time.Millisecond
	setMode(t, s, runtimeconfig.TicketTriageObserve)
	return fixture{Service: s, log: log, calls: calls, cache: cache}
}

// create makes a ticket as the handler does, and reports whether it was recorded.
func (f fixture) create(t *testing.T, user, subject, message string) *postgresql.Ticket {
	t.Helper()
	wanted := f.Wanted(t.Context())
	tx, err := f.db.Tx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	created := tx.Ticket.Create().SetTicketID("TK-" + subject).SetCreatorUserID(user).SetSubject(subject).SetCategory("分类").SaveX(t.Context())
	tx.TicketMessage.Create().SetTicketID(created.ID).SetSenderRole(ticketmessage.SenderRoleUser).SetMessage(message).ExecX(t.Context())
	if wanted {
		f.Record(t.Context(), tx, created.ID)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if wanted {
		f.Wake()
	}
	return created
}

func (f fixture) rowOf(t *testing.T, of *postgresql.Ticket) *postgresql.TicketTriage {
	t.Helper()
	return f.db.Ticket.GetX(t.Context(), of.ID).QueryTriage().OnlyX(t.Context())
}

func TestTicketIsJudged(t *testing.T) {
	f := newFixture(t, openSQLite(t), answerWith(validAnswer))
	created := f.create(t, "owner", "上传失败", "一直转圈 someone@example.com")
	if row := f.rowOf(t, created); row.State != tickettriage.StatePending || row.SuggestedAction != nil || row.Mode != tickettriage.ModeObserve || row.DecidedAt != nil {
		t.Errorf("recorded %v", row)
	}
	f.sweep(t.Context())
	row := f.rowOf(t, created)
	if row.State != tickettriage.StateDone || row.Topic != topicUploadFailed || *row.SuggestedAction != actionAsk || strings.Join(row.MissingDetails, ",") != "error_text" ||
		row.Summary != "上传失败" || row.Language != languageSimplifiedChinese || row.Model != "a-model" || row.PromptVersion != promptVersion || row.ErrorCode != "" ||
		row.Attempts != 1 || row.PromptTokens != 700 || row.CompletionTokens != 40 || row.DecidedAt == nil || row.ClaimedAt != nil ||
		row.DuplicateOf != nil || row.Verdict != nil || row.VerdictByUserID != nil || row.VerdictAt != nil {
		t.Errorf("judged %v", row)
	}
	lines := strings.Split(strings.TrimSpace(f.log.String()), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "ticket="+created.TicketID+" topic=upload_failed action=ask duration=") || !strings.HasSuffix(lines[0], "error=") {
		t.Errorf("log %q", lines)
	}
	for _, text := range []string{"一直转圈", "example.com", "分类", testKey, "owner"} {
		if strings.Contains(f.log.String(), text) {
			t.Errorf("the log contains %q", text)
		}
	}
	// Nothing about the ticket itself changes.
	after := f.db.Ticket.GetX(t.Context(), created.ID)
	if after.Status != created.Status || !after.UpdatedAt.Equal(created.UpdatedAt) || f.db.TicketMessage.Query().CountX(t.Context()) != 1 {
		t.Errorf("the ticket became %v", after)
	}
	// It is judged once.
	f.sweep(t.Context())
	if f.calls.Load() != 1 {
		t.Errorf("%d requests for one ticket", f.calls.Load())
	}
	f.db.Ticket.DeleteOneID(created.ID).ExecX(t.Context())
	if f.db.TicketTriage.Query().ExistX(t.Context()) {
		t.Error("the judgement outlived its ticket")
	}
}

func TestOnlyTheTextIsSent(t *testing.T) {
	var body string
	f := newFixture(t, openSQLite(t), func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		_, _ = io.WriteString(w, completion(validAnswer))
	})
	created := f.create(t, "the-owner-of-it", "主题", "正文 1234567890")
	f.db.TicketMessage.Create().SetTicketID(created.ID).SetMessage("内部备注").SetInternal(true).SetSenderRole(ticketmessage.SenderRoleAdmin).ExecX(t.Context())
	f.db.TicketMessage.Create().SetTicketID(created.ID).SetMessage("后来的回复").SetSenderRole(ticketmessage.SenderRoleUser).ExecX(t.Context())
	f.sweep(t.Context())
	if !strings.Contains(body, "主题") || !strings.Contains(body, "正文 [number]") || !strings.Contains(body, "分类") {
		t.Errorf("sent %s", body)
	}
	for _, private := range []string{"the-owner-of-it", "1234567890", "内部备注", "后来的回复", created.TicketID} {
		if strings.Contains(body, private) {
			t.Errorf("%q was sent", private)
		}
	}
}

func TestTicketThatCannotBeJudged(t *testing.T) {
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code); _, _ = io.WriteString(w, testKey) }
	}
	for name, tc := range map[string]struct {
		handler http.HandlerFunc
		prepare func(*testing.T, fixture)
		code    failure
		calls   int32
	}{
		"busy":        {status(429), nil, "provider_status_429", 2},
		"key refused": {status(401), nil, "provider_status_401", 1},
		"redirect": {func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "https://example.com/", http.StatusFound)
		}, nil, "provider_status_302", 1},
		"huge":             {endless, nil, failProviderTooLarge, 1},
		"another format":   {answerWith("关闭"), nil, failAnswerFormat, 1},
		"another topic":    {answerWith(strings.Replace(validAnswer, "upload_failed", "x", 1)), nil, failAnswerTopic, 1},
		"Redis down":       {answerWith(validAnswer), func(_ *testing.T, f fixture) { f.cache.Close() }, failLimitsUnchecked, 0},
		"no Redis":         {answerWith(validAnswer), func(_ *testing.T, f fixture) { f.redis = nil }, failLimitsUnchecked, 0},
		"message not read": {answerWith(validAnswer), func(t *testing.T, f fixture) { f.db.TicketMessage.Delete().ExecX(t.Context()) }, failInternal, 0},
		"panic":            {answerWith(validAnswer), func(_ *testing.T, f fixture) { f.model = nil }, failInternal, 0},
		"no time": {func(_ http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
		}, func(_ *testing.T, f fixture) { f.model.timeout = 50 * time.Millisecond }, failProviderTimeout, 2},
	} {
		t.Run(strings.ReplaceAll(name, " ", "_"), func(t *testing.T) {
			f := newFixture(t, openSQLite(t), tc.handler)
			created := f.create(t, "owner", "上传失败", "一直转圈")
			if tc.prepare != nil {
				tc.prepare(t, f)
			}
			f.sweep(t.Context())
			row := f.rowOf(t, created)
			if row.State != tickettriage.StateFailed || row.ErrorCode != string(tc.code) || *row.SuggestedAction != actionHuman || row.Topic != "" || row.Summary != "" || row.DecidedAt == nil {
				t.Errorf("row %v, want the error %s", row, tc.code)
			}
			if f.calls.Load() != tc.calls {
				t.Errorf("%d requests, want %d", f.calls.Load(), tc.calls)
			}
			if log := f.log.String(); !strings.Contains(log, "action=human") || !strings.Contains(log, "error="+string(tc.code)) || strings.Contains(log, testKey) || strings.Contains(log, "转圈") {
				t.Errorf("log %q", log)
			}
		})
	}
}

func TestLimitsOfADay(t *testing.T) {
	f := newFixture(t, openSQLite(t), answerWith(validAnswer))
	f.cfg.perUser, f.cfg.daily = 2, 3
	codes := func(user string, count int) string {
		t.Helper()
		var got []string
		for i := range count {
			created := f.create(t, user, fmt.Sprint(user, i), strings.Repeat(string(rune('a'+i)), 30))
			f.sweep(t.Context())
			got = append(got, f.rowOf(t, created).ErrorCode)
		}
		return strings.Join(got, ",")
	}
	if got := codes("one", 4); got != ",,user_daily_limit,user_daily_limit" {
		t.Errorf("the first user got %q", got)
	}
	// What was refused to one user does not count for the others.
	if got := codes("two", 2); got != ",daily_limit" {
		t.Errorf("the second user got %q", got)
	}
	if f.calls.Load() != 3 {
		t.Errorf("%d requests", f.calls.Load())
	}
	for _, key := range f.cache.Keys() {
		if f.cache.TTL(key) != limitWindow || strings.Contains(key, "one") || strings.Contains(key, "two") {
			t.Errorf("key %s for %s", key, f.cache.TTL(key))
		}
	}
	f.cache.FastForward(limitWindow)
	if got := codes("three", 1); got != "" {
		t.Errorf("after a day: %q", got)
	}
}

func TestModeOffJudgesNothing(t *testing.T) {
	f := newFixture(t, openSQLite(t), answerWith(validAnswer))
	before := f.create(t, "owner", "a", "上传失败")
	setMode(t, f.Service, runtimeconfig.TicketTriageOff)
	f.create(t, "owner", "b", "上传失败")
	f.sweep(t.Context())
	if got := f.db.TicketTriage.Query().CountX(t.Context()); got != 1 || f.calls.Load() != 0 {
		t.Errorf("%d rows and %d requests", got, f.calls.Load())
	}
	if f.rowOf(t, before).State != tickettriage.StatePending {
		t.Error("the row from before was judged")
	}
	// Switched on again in time, it is taken up; "auto" does the same for now.
	setMode(t, f.Service, runtimeconfig.TicketTriageAuto)
	f.sweep(t.Context())
	if row := f.rowOf(t, before); row.State != tickettriage.StateDone || row.Mode != tickettriage.ModeObserve {
		t.Errorf("row %v", row)
	}
	if !f.Wanted(t.Context()) {
		t.Error("auto does not record new tickets")
	}
	f.settings = runtimeconfig.New(runtimeconfig.Snapshot{TicketTriageMode: runtimeconfig.TicketTriageObserve}, brokenStore{})
	if f.Wanted(t.Context()) {
		t.Error("a mode that cannot be read is not off")
	}
	f.settings = runtimeconfig.New(runtimeconfig.Snapshot{TicketTriageMode: runtimeconfig.TicketTriageObserve}, slowStore{})
	if started := time.Now(); f.Wanted(t.Context()) || time.Since(started) > 5*modeTimeout {
		t.Errorf("a slow mode held up the ticket for %s", time.Since(started))
	}
}

type brokenStore struct{ runtimeconfig.Store }

func (brokenStore) Load(context.Context) (runtimeconfig.Snapshot, bool, error) {
	return runtimeconfig.Snapshot{}, false, io.ErrUnexpectedEOF
}

type slowStore struct{ runtimeconfig.Store }

func (slowStore) Load(ctx context.Context) (runtimeconfig.Snapshot, bool, error) {
	<-ctx.Done()
	return runtimeconfig.Snapshot{}, false, ctx.Err()
}

func TestRowsThatARestartLeft(t *testing.T) {
	f := newFixture(t, openSQLite(t), answerWith(validAnswer))
	now := time.Now()
	left := func(name string, age time.Duration, claimed time.Duration) *postgresql.Ticket {
		created := f.db.Ticket.Create().SetTicketID(name).SetCreatorUserID(name).SetSubject("上传失败").SaveX(t.Context())
		f.db.TicketMessage.Create().SetTicketID(created.ID).SetSenderRole(ticketmessage.SenderRoleUser).SetMessage("一直转圈").ExecX(t.Context())
		row := f.db.TicketTriage.Create().SetTicketID(created.ID).SetMode(tickettriage.ModeObserve).SetCreatedAt(now.Add(-age))
		if claimed > 0 {
			row.SetClaimedAt(now.Add(-claimed)).SetAttempts(1)
		}
		row.ExecX(t.Context())
		return created
	}
	lease := f.cfg.timeout + claimMargin
	waiting := left("waiting", time.Minute, 0)
	abandoned := left("abandoned", 2*time.Minute, lease+time.Second)
	taken := left("taken", time.Minute, lease-5*time.Second)
	old := left("old", maxAge+time.Second, 0)
	oldTaken := left("old-taken", maxAge+time.Second, lease-5*time.Second)
	oldAbandoned := left("old-abandoned", time.Hour, 30*time.Minute)

	ctx, stop := context.WithCancel(t.Context())
	wait := f.Start(ctx)
	eventually(t, func() bool { return f.calls.Load() == 2 && f.rowOf(t, abandoned).State == tickettriage.StateDone })
	stop()
	wait()
	for _, tc := range []struct {
		of       *postgresql.Ticket
		state    tickettriage.State
		code     string
		attempts int
	}{
		{waiting, tickettriage.StateDone, "", 1},
		{abandoned, tickettriage.StateDone, "", 2},
		{taken, tickettriage.StatePending, "", 1},
		{old, tickettriage.StateFailed, "expired", 0},
		{oldTaken, tickettriage.StatePending, "", 1},
		{oldAbandoned, tickettriage.StateFailed, "expired", 1},
	} {
		if row := f.rowOf(t, tc.of); row.State != tc.state || row.ErrorCode != tc.code || row.Attempts != tc.attempts {
			t.Errorf("%s: %v", tc.of.TicketID, row)
		}
	}
	if strings.Count(f.log.String(), "error=expired") != 2 {
		t.Errorf("log %s", f.log)
	}
}

func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); !condition(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("it did not happen")
		}
	}
}

func TestWakeStartsTheWork(t *testing.T) {
	f := newFixture(t, openSQLite(t), answerWith(validAnswer))
	for range 3 {
		f.Wake() // never waits, also without a worker
	}
	ctx, stop := context.WithCancel(t.Context())
	wait := f.Start(ctx)
	created := f.create(t, "owner", "a", "上传失败")
	eventually(t, func() bool { return f.rowOf(t, created).State == tickettriage.StateDone })
	stop()
	wait()
}

func TestShutdownGivesTheTicketBack(t *testing.T) {
	asked := make(chan struct{})
	f := newFixture(t, openSQLite(t), func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(asked)
		<-r.Context().Done()
	})
	created := f.create(t, "owner", "a", "上传失败")
	later := f.create(t, "owner", "b", "登录不了")
	ctx, stop := context.WithCancel(t.Context())
	wait := f.Start(ctx)
	<-asked
	started := time.Now()
	stop()
	wait()
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("the shutdown waited %s", took)
	}
	if row := f.rowOf(t, created); row.State != tickettriage.StatePending || row.ClaimedAt != nil || row.Attempts != 1 {
		t.Errorf("row %v", row)
	}
	if row := f.rowOf(t, later); row.State != tickettriage.StatePending || row.Attempts != 0 {
		t.Errorf("row %v", row)
	}
	if f.calls.Load() != 1 || f.log.String() != "" {
		t.Errorf("%d requests, log %q", f.calls.Load(), f.log)
	}
}

// What happened to the row in the meantime counts, not the late answer.
func TestLateResultIsDropped(t *testing.T) {
	var f fixture
	var meanwhile func()
	f = newFixture(t, openSQLite(t), func(w http.ResponseWriter, _ *http.Request) {
		meanwhile()
		_, _ = io.WriteString(w, completion(validAnswer))
	})
	created := f.create(t, "owner", "a", "上传失败")
	meanwhile = func() {
		f.db.TicketTriage.Update().Where(tickettriage.TicketIDEQ(created.ID)).AddAttempts(1).
			SetState(tickettriage.StateFailed).SetErrorCode("other").ExecX(t.Context())
	}
	f.sweep(t.Context())
	if row := f.rowOf(t, created); row.State != tickettriage.StateFailed || row.ErrorCode != "other" || row.Topic != "" {
		t.Errorf("row %v", row)
	}
	deleted := f.create(t, "owner", "b", "登录不了")
	meanwhile = func() { f.db.Ticket.DeleteOneID(deleted.ID).ExecX(t.Context()) }
	f.sweep(t.Context())
	if f.calls.Load() != 2 || f.log.String() != "" {
		t.Errorf("%d requests, log %q", f.calls.Load(), f.log)
	}
}

func TestRepeatedTicket(t *testing.T) {
	const text = "机器人查不到我的数据，已经授权过了，请帮我看一下是什么原因"
	f := newFixture(t, openSQLite(t), answerWith(validAnswer))
	// duplicateOf creates an earlier ticket, a later one, and says which of the
	// earlier ones the later one repeats.
	number := 0
	duplicateOf := func(earlier, later string, change func(*postgresql.TicketUpdateOne)) bool {
		t.Helper()
		f.db.Ticket.Delete().ExecX(t.Context())
		f.cache.FlushAll()
		number++
		first := f.create(t, "owner", fmt.Sprint("first", number), earlier)
		f.db.Ticket.UpdateOneID(first.ID).SetSubject("机器人").ExecX(t.Context())
		if change != nil {
			update := f.db.Ticket.UpdateOneID(first.ID)
			change(update)
			update.ExecX(t.Context())
		}
		second := f.create(t, "owner", fmt.Sprint("second", number), later)
		f.db.Ticket.UpdateOneID(second.ID).SetSubject("机器人").ExecX(t.Context())
		f.sweep(t.Context())
		if row := f.rowOf(t, first); row.DuplicateOf != nil {
			t.Errorf("the first one is a duplicate of %s", *row.DuplicateOf)
		}
		row := f.rowOf(t, second)
		if row.DuplicateOf != nil && *row.DuplicateOf != first.TicketID {
			t.Errorf("duplicate of %s", *row.DuplicateOf)
		}
		// The suggestion stays the one of the model and the rules.
		if *row.SuggestedAction != actionAsk || row.State != tickettriage.StateDone {
			t.Errorf("row %v", row)
		}
		return row.DuplicateOf != nil
	}
	if !duplicateOf(text, text+"！！", nil) {
		t.Error("the same text is no duplicate")
	}
	if !duplicateOf(text, text, func(u *postgresql.TicketUpdateOne) { u.SetStatus(ticket.StatusPendingUser) }) {
		t.Error("a ticket that waits for its owner is finished")
	}
	for name, got := range map[string]bool{
		"another text":     duplicateOf(text, "想改绑定的邮箱", nil),
		"another account":  duplicateOf(text+"12345678", text+"87654321", nil),
		"a resolved one":   duplicateOf(text, text, func(u *postgresql.TicketUpdateOne) { u.SetStatus(ticket.StatusResolved) }),
		"a closed one":     duplicateOf(text, text, func(u *postgresql.TicketUpdateOne) { u.SetStatus(ticket.StatusClosed) }),
		"somebody else's":  duplicateOf(text, text, func(u *postgresql.TicketUpdateOne) { u.SetCreatorUserID("other") }),
		"one of last week": duplicateOfOld(t, f, text),
	} {
		if got {
			t.Errorf("%s makes a duplicate", name)
		}
	}
}

func duplicateOfOld(t *testing.T, f fixture, text string) bool {
	t.Helper()
	f.db.Ticket.Delete().ExecX(t.Context())
	old := f.db.Ticket.Create().SetTicketID("old").SetCreatorUserID("owner").SetSubject("机器人").SetCreatedAt(time.Now().Add(-duplicateWindow - time.Minute)).SaveX(t.Context())
	f.db.TicketMessage.Create().SetTicketID(old.ID).SetMessage(text).SetSenderRole(ticketmessage.SenderRoleUser).ExecX(t.Context())
	created := f.create(t, "owner", "机器人", text)
	f.sweep(t.Context())
	return f.rowOf(t, created).DuplicateOf != nil
}

// A row that cannot be written must not cost anybody the ticket.
func TestRecordFaultKeepsTheTicket(t *testing.T) {
	f := newFixture(t, openSQLite(t), answerWith(validAnswer))
	f.db.TicketTriage.Use(func(postgresql.Mutator) postgresql.Mutator {
		return postgresql.MutateFunc(func(context.Context, postgresql.Mutation) (postgresql.Value, error) { panic("broken") })
	})
	f.create(t, "owner", "a", "上传失败")
	if f.db.Ticket.Query().CountX(t.Context()) != 1 || f.db.TicketMessage.Query().CountX(t.Context()) != 1 || f.db.TicketTriage.Query().ExistX(t.Context()) {
		t.Error("the ticket is incomplete")
	}
	if !strings.Contains(f.log.String(), "a new ticket will not be judged") {
		t.Errorf("log %q", f.log)
	}
}

// A database that stays away is logged once, not at every sweep.
func TestFaultOfTheDatabaseIsLoggedOnce(t *testing.T) {
	f := newFixture(t, openSQLite(t), answerWith(validAnswer))
	_ = f.db.Close()
	for range 3 {
		f.sweep(t.Context())
	}
	if got := strings.Count(f.log.String(), "cannot read its rows"); got != 1 {
		t.Errorf("logged %d times: %s", got, f.log)
	}
}
