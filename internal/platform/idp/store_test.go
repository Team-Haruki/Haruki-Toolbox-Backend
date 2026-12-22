package idp

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/idppg"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/mattn/go-sqlite3"
)

// newTestStore returns a store on an empty database, without its tables.
func newTestStore(t *testing.T) *Store {
	t.Helper()
	driver, err := entsql.Open(dialect.SQLite, "file:"+filepath.Join(t.TempDir(), "idp.db")+"?_fk=1&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	client := idppg.NewClient(idppg.Driver(driver))
	t.Cleanup(func() { _ = client.Close() })
	return NewStore(client, true)
}

func newMigratedTestStore(t *testing.T) *Store {
	t.Helper()
	store := newTestStore(t)
	if err := store.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	return store
}

func must[T any](t *testing.T) func(T, error) T {
	return func(value T, err error) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
}

func TestTheFirstLookAtARequestDecides(t *testing.T) {
	store := newMigratedTestStore(t)
	start := time.Now().UTC().Truncate(time.Microsecond)
	first := Transaction{ID: TransactionID("challenge"), BrowserHash: Hash("cookie"), StartedAt: start, Original: Account{IdentityID: "alice", SessionID: "session-1"}}
	if got := must[Transaction](t)(store.Begin(t.Context(), first)); got != first {
		t.Fatalf("begin = %+v, want %+v", got, first)
	}
	again := Transaction{ID: first.ID, BrowserHash: Hash("other cookie"), StartedAt: start.Add(time.Minute), Original: Account{IdentityID: "bob", SessionID: "session-2"}}
	if got := must[Transaction](t)(store.Begin(t.Context(), again)); got != first {
		t.Errorf("the second look = %+v, want %+v", got, first)
	}
	if _, found, err := store.Transaction(t.Context(), TransactionID("unknown")); found || err != nil {
		t.Errorf("unknown transaction: %t %v", found, err)
	}
}

func TestATransactionIsAnsweredOnce(t *testing.T) {
	store := newMigratedTestStore(t)
	id := TransactionID("challenge")
	must[Transaction](t)(store.Begin(t.Context(), Transaction{ID: id, BrowserHash: Hash("cookie"), StartedAt: time.Now()}))

	var answers atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if first, err := store.Answer(context.Background(), id); err != nil {
				t.Error(err)
			} else if first {
				answers.Add(1)
			}
		})
	}
	wg.Wait()
	if answers.Load() != 1 {
		t.Errorf("%d calls answered the transaction, want 1", answers.Load())
	}
	if stored, _, _ := store.Transaction(t.Context(), id); !stored.Answered {
		t.Error("the transaction is not marked as answered")
	}
	if err := store.Reopen(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if !must[bool](t)(store.Answer(t.Context(), id)) {
		t.Error("a reopened transaction cannot be answered")
	}
	if must[bool](t)(store.Answer(t.Context(), TransactionID("unknown"))) {
		t.Error("an unknown transaction was answered")
	}
}

func TestAFailedTransactionCanStillBeAnswered(t *testing.T) {
	store := newMigratedTestStore(t)
	id := TransactionID("challenge")
	must[Transaction](t)(store.Begin(t.Context(), Transaction{ID: id, BrowserHash: Hash("cookie"), StartedAt: time.Now()}))
	if err := store.Fail(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if stored, _, err := store.Transaction(t.Context(), id); !stored.Failed || stored.Answered || err != nil {
		t.Errorf("after the failure: %+v, %v", stored, err)
	}
	if !must[bool](t)(store.Answer(t.Context(), id)) {
		t.Error("Hydra cannot be told of the failure")
	}
	if err := store.Reopen(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	if stored, _, err := store.Transaction(t.Context(), id); !stored.Failed || stored.Answered || err != nil {
		t.Errorf("after an answer that got lost: %+v, %v", stored, err)
	}
}

func TestRebindChangesTheBrowserAlone(t *testing.T) {
	store := newMigratedTestStore(t)
	want := Transaction{ID: TransactionID("challenge"), BrowserHash: Hash("cookie"), StartedAt: time.Now().UTC().Truncate(time.Microsecond), Original: Account{IdentityID: "alice", SessionID: "session-1"}}
	must[Transaction](t)(store.Begin(t.Context(), want))
	want.BrowserHash = Hash("other cookie")
	if err := store.Rebind(t.Context(), want.ID, want.BrowserHash); err != nil {
		t.Fatal(err)
	}
	if got, _, err := store.Transaction(t.Context(), want.ID); got != want || err != nil {
		t.Errorf("after the change = %+v, %v, want %+v", got, err, want)
	}
}

func TestSignedInForNeedsAFirstFactorOfThisSessionAndRequest(t *testing.T) {
	began := time.Now().UTC().Truncate(time.Microsecond)
	session := Session{Account: Account{IdentityID: "alice", SessionID: "session-1"}, IssuedAt: began}
	match := Login{TransactionID: "transaction", IdentityID: "alice", SessionID: "session-1", Method: "password", AssuranceLevel: FirstFactor, AuthenticatedAt: began.Add(time.Hour)}
	for name, test := range map[string]struct {
		change func(*Login)
		want   bool
	}{
		"a refresh of the session":        {func(*Login) {}, true},
		"the sign-in that began it":       {func(l *Login) { l.SessionID, l.AuthenticatedAt = "", began }, true},
		"the same, stored more precisely": {func(l *Login) { l.SessionID, l.AuthenticatedAt = "", began.Add(999*time.Nanosecond) }, true},
		"a sign-in that began another":    {func(l *Login) { l.SessionID, l.AuthenticatedAt = "", began.Add(20*time.Millisecond) }, false},
		"another session":                 {func(l *Login) { l.SessionID = "session-2" }, false},
		"another request":                 {func(l *Login) { l.TransactionID = "other" }, false},
		"no request":                      {func(l *Login) { l.TransactionID = "" }, false},
		"another user":                    {func(l *Login) { l.IdentityID = "bob" }, false},
		"a second factor":                 {func(l *Login) { l.AssuranceLevel = SecondFactor }, false},
	} {
		t.Run(name, func(t *testing.T) {
			store := newMigratedTestStore(t)
			login := match
			test.change(&login)
			if err := store.RecordLogin(t.Context(), login); err != nil {
				t.Fatal(err)
			}
			if got := must[bool](t)(store.SignedInFor(t.Context(), "transaction", session)); got != test.want {
				t.Errorf("signed in: %t, want %t", got, test.want)
			}
		})
	}
}

func TestLoginsOfASession(t *testing.T) {
	store := newMigratedTestStore(t)
	began := time.Now().UTC().Truncate(time.Microsecond)
	first := Login{TransactionID: "transaction", IdentityID: "alice", Method: "password", AssuranceLevel: FirstFactor, AuthenticatedAt: began}
	second := Login{IdentityID: "alice", SessionID: "session-1", Method: "totp", AssuranceLevel: SecondFactor, AuthenticatedAt: began.Add(time.Minute)}
	otherUser, otherSession, earlier := second, second, first
	otherUser.IdentityID, otherSession.SessionID, earlier.AuthenticatedAt = "bob", "session-2", began.Add(-time.Minute)
	for _, login := range []Login{first, otherUser, second, otherSession, earlier} {
		if err := store.RecordLogin(t.Context(), login); err != nil {
			t.Fatal(err)
		}
	}
	session := Session{Account: Account{IdentityID: "alice", SessionID: "session-1"}, IssuedAt: began}
	if got, want := must[[]Login](t)(store.Logins(t.Context(), session)), []Login{second, first}; !slices.Equal(got, want) {
		t.Errorf("logins = %+v, want %+v", got, want)
	}
}

func TestSecondFactorAtIsTheLatestOfTheSession(t *testing.T) {
	store := newMigratedTestStore(t)
	if at := must[time.Time](t)(store.SecondFactorAt(t.Context(), "session-1")); !at.IsZero() {
		t.Errorf("without a sign-in: %v", at)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	for _, login := range []Login{
		{IdentityID: "alice", SessionID: "session-1", AssuranceLevel: SecondFactor, AuthenticatedAt: now.Add(-time.Hour)},
		{IdentityID: "alice", SessionID: "session-1", AssuranceLevel: SecondFactor, AuthenticatedAt: now.Add(-2 * time.Hour)},
		{IdentityID: "alice", SessionID: "session-1", AssuranceLevel: FirstFactor, AuthenticatedAt: now},
		{IdentityID: "alice", SessionID: "session-2", AssuranceLevel: SecondFactor, AuthenticatedAt: now},
	} {
		if err := store.RecordLogin(t.Context(), login); err != nil {
			t.Fatal(err)
		}
	}
	if at := must[time.Time](t)(store.SecondFactorAt(t.Context(), "session-1")); !at.Equal(now.Add(-time.Hour)) {
		t.Errorf("second factor at %v, want %v", at, now.Add(-time.Hour))
	}
}

func TestHydraSessionsOfAKratosSession(t *testing.T) {
	store := newMigratedTestStore(t)
	alice, bob := Account{IdentityID: "alice", SessionID: "session-1"}, Account{IdentityID: "bob", SessionID: "session-2"}
	link := func(sid string, account Account) {
		t.Helper()
		if err := store.LinkHydraSession(t.Context(), sid, account); err != nil {
			t.Fatal(err)
		}
	}
	link("sid-1", alice)
	link("sid-2", bob)
	link("sid-3", bob)
	link("sid-3", alice) // The browser signed in again.

	if account := must[Account](t)(store.HydraSession(t.Context(), "sid-3")); account != alice {
		t.Errorf("sid-3 = %+v, want %+v", account, alice)
	}
	sids := must[[]string](t)(store.HydraSessions(t.Context(), "session-1"))
	slices.Sort(sids)
	if !slices.Equal(sids, []string{"sid-1", "sid-3"}) {
		t.Errorf("sessions of session-1: %v", sids)
	}
	link("sid-4", Account{IdentityID: "alice", SessionID: "session-4"})
	sids = must[[]string](t)(store.HydraSessionsOfIdentity(t.Context(), "alice"))
	slices.Sort(sids)
	if !slices.Equal(sids, []string{"sid-1", "sid-3", "sid-4"}) {
		t.Errorf("sessions of alice: %v", sids)
	}
	replaced := Account{IdentityID: "alice", SessionID: "session-3"}
	if err := store.MoveHydraSessions(t.Context(), "session-1", replaced); err != nil {
		t.Fatal(err)
	}
	for sid, want := range map[string]Account{"sid-1": replaced, "sid-2": bob, "sid-3": replaced} {
		if account := must[Account](t)(store.HydraSession(t.Context(), sid)); account != want {
			t.Errorf("%s after the move = %+v, want %+v", sid, account, want)
		}
	}
	if err := store.ForgetHydraSession(t.Context(), "sid-1"); err != nil {
		t.Fatal(err)
	}
	if account := must[Account](t)(store.HydraSession(t.Context(), "sid-1")); account != (Account{}) {
		t.Errorf("a forgotten session = %+v", account)
	}
}

func TestTheLogoutSessionIsTheLastOneNoted(t *testing.T) {
	store := newMigratedTestStore(t)
	for _, want := range []LogoutSession{
		{Unnamed: true},
		{Account: Account{IdentityID: "alice", SessionID: "session-1"}, Unnamed: true},
		{Account: Account{IdentityID: "bob", SessionID: "session-2"}},
	} {
		if err := store.RememberLogoutSession(t.Context(), "l", want); err != nil {
			t.Fatal(err)
		}
		if got := must[LogoutSession](t)(store.LogoutSession(t.Context(), "l")); got != want {
			t.Errorf("logout session = %+v, want %+v", got, want)
		}
	}
	if got := must[LogoutSession](t)(store.LogoutSession(t.Context(), "unknown")); got != (LogoutSession{}) {
		t.Errorf("an unknown request: %+v", got)
	}
}

func TestCleanupDeletesOldRowsOnly(t *testing.T) {
	store := newMigratedTestStore(t)
	begin := time.Now()
	must[Transaction](t)(store.Begin(t.Context(), Transaction{ID: "t", BrowserHash: "b", StartedAt: begin}))
	if err := errors.Join(
		store.RecordLogin(t.Context(), Login{IdentityID: "alice", SessionID: "session-1", AssuranceLevel: SecondFactor, AuthenticatedAt: begin}),
		store.LinkHydraSession(t.Context(), "sid", Account{IdentityID: "alice", SessionID: "session-1"}),
		store.RememberLogoutSession(t.Context(), "l", LogoutSession{Unnamed: true}),
	); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		after time.Duration
		want  int
	}{{TransactionTTL - time.Minute, 0}, {TransactionTTL + time.Minute, 2}, {sessionTTL - time.Minute, 0}, {sessionTTL + time.Minute, 2}} {
		if got := must[int](t)(store.Cleanup(t.Context(), begin.Add(step.after))); got != step.want {
			t.Errorf("after %v: %d rows deleted, want %d", step.after, got, step.want)
		}
	}
}

func TestAMissingDatabaseIsUnavailable(t *testing.T) {
	store := newTestStore(t) // no tables
	_, beginErr := store.Begin(t.Context(), Transaction{ID: "t", BrowserHash: "b", StartedAt: time.Now()})
	_, answerErr := store.Answer(t.Context(), "t")
	_, signedInErr := store.SignedInFor(t.Context(), "t", Session{})
	_, factorErr := store.SecondFactorAt(t.Context(), "s")
	_, sessionErr := store.HydraSession(t.Context(), "sid")
	_, sessionsErr := store.HydraSessions(t.Context(), "s")
	_, identityErr := store.HydraSessionsOfIdentity(t.Context(), "alice")
	_, loginsErr := store.Logins(t.Context(), Session{})
	_, logoutErr := store.LogoutSession(t.Context(), "l")
	for name, err := range map[string]error{
		"begin": beginErr, "answer": answerErr, "signed in": signedInErr, "second factor": factorErr, "session": sessionErr, "sessions": sessionsErr,
		"sessions of a user": identityErr, "logins": loginsErr, "logout": logoutErr,
		"record": store.RecordLogin(t.Context(), Login{IdentityID: "alice", AssuranceLevel: FirstFactor}),
		"link":   store.LinkHydraSession(t.Context(), "sid", Account{IdentityID: "alice", SessionID: "s"}),
		"reopen": store.Reopen(t.Context(), "t"),
		"fail":   store.Fail(t.Context(), "t"),
		"rebind": store.Rebind(t.Context(), "t", "b"),
		"move":   store.MoveHydraSessions(t.Context(), "s", Account{IdentityID: "alice", SessionID: "s2"}),
		"forget": store.ForgetHydraSession(t.Context(), "sid"),
		"leave":  store.RememberLogoutSession(t.Context(), "l", LogoutSession{}),
	} {
		if !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: %v, want ErrUnavailable", name, err)
		}
	}
}

// The maintenance creates the tables when the database was not there at the
// start, and goes on until it is told to stop.
func TestMaintenanceCreatesTheTables(t *testing.T) {
	store := newTestStore(t)
	ctx, cancel := context.WithCancel(t.Context())
	wait := startMaintenance(ctx, store, harukiLogger.NewLogger("test", "ERROR", io.Discard), time.Hour, time.Millisecond)
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, _, err := store.Transaction(t.Context(), "t"); err == nil {
			break
		} else if time.Now().After(deadline) {
			t.Fatal(err)
		}
	}
	cancel()
	wait()
	StartMaintenance(t.Context(), nil, nil)() // no store: nothing to do
}

// Without autoMigrate the tables are somebody else's job, and Migrate tells when
// it was not done.
func TestTablesAreOnlyCheckedWithoutAutoMigrate(t *testing.T) {
	for _, statement := range []string{
		"DROP TABLE login_transactions", "DROP TABLE login_records", "DROP TABLE hydra_sessions", "DROP TABLE logout_requests",
		"ALTER TABLE login_transactions DROP COLUMN answered_at",
	} {
		t.Run(statement, func(t *testing.T) {
			driver, err := entsql.Open(dialect.SQLite, "file:"+filepath.Join(t.TempDir(), "idp.db")+"?_fk=1")
			if err != nil {
				t.Fatal(err)
			}
			client := idppg.NewClient(idppg.Driver(driver))
			t.Cleanup(func() { _ = client.Close() })
			if err := client.Schema.Create(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := NewStore(client, false).Migrate(t.Context()); err != nil {
				t.Fatalf("with all tables: %v", err)
			}
			if _, err := driver.ExecContext(t.Context(), statement); err != nil {
				t.Fatal(err)
			}
			store := NewStore(client, false)
			for range 2 {
				if err := store.Migrate(t.Context()); !errors.Is(err, ErrUnavailable) {
					t.Errorf("migrate = %v, want ErrUnavailable and nothing created", err)
				}
			}
		})
	}
}
