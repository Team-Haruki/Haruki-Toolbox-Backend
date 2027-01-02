package userpasswordreset

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/lib/pq"
)

// mailEntries waits for count entries about recovery mails and returns their
// users and reasons.
func (t *recoveryTest) mailEntries(count int) (entries []string) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		rows := t.db.SystemLog.Query().Where(systemlog.ActionEQ(mailnotify.RecordAccountRecovery)).Order(systemlog.ByID()).AllX(t.Context())
		if len(rows) < count && time.Now().Before(deadline) {
			continue
		}
		for _, row := range rows {
			entries = append(entries, fmt.Sprint(*row.TargetID, " ", row.Metadata["reason"]))
			if row.ActorUserID != nil || row.IP != nil || row.UserAgent != nil || len(row.Metadata) != 1 || strings.Contains(row.String(), "@") {
				t.Errorf("the entry tells more than what became of the mail: %v", row)
			}
		}
		return entries
	}
}

func TestRecoveryMailsAreRecorded(t *testing.T) {
	test := newRecoveryTest(t)
	var answers []string
	begin := func(email string, sendErr error) {
		t.Helper()
		test.redis.FlushAll() // or the limits would end this
		test.mailErr.Store(&sendErr)
		status, header, body := test.begin(email)
		header.Del("X-Request-Id")
		header.Del("Date") // the second may end between two answers
		answers = append(answers, fmt.Sprint(status, header, body))
	}
	refused := fmt.Errorf("%w: 550 <owner@example.com>", harukiSMTP.ErrRecipientRefused)
	want := []string{"1000000001 ok", "1000000001 mailbox_refused", "1000000001 mail_failed"}
	for i, err := range []error{nil, refused, errors.New("no mail today")} {
		begin("owner@example.com", err)
		if got := test.mailEntries(i + 1); !slices.Equal(got, want[:i+1]) {
			t.Fatalf("entries = %q, want %q", got, want[:i+1])
		}
	}
	begin("newcomer@example.com", nil) // can sign in, but has no Toolbox account
	begin("nobody@example.com", nil)
	// The mails go out one after the other, so the entry of this one is the last.
	begin("owner@example.com", nil)
	if got := test.mailEntries(4); !slices.Equal(got, append(want, "1000000001 ok")) {
		t.Fatalf("entries = %q", got)
	}
	// Whoever asks cannot see any of it.
	if slices.Sort(answers); len(slices.Compact(answers)) != 1 {
		t.Fatalf("the answers differ: %q", answers)
	}
}

// The entry is written after the answer. A database that hangs delays neither
// the answer nor, for long, the mails of others.
func TestAnswerDoesNotWaitForTheRecord(t *testing.T) {
	test := newRecoveryTest(t)
	db, err := sql.Open("postgres", pgtest.Schema(t, "ADMIN_AGENT_TEST_PG"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	client := postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", db)))
	if err := client.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	test.service.api.DBManager.DB = client
	hold, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = hold.Rollback() }()
	// Not system_logs: the request has an entry there, which is written before the
	// answer, for an address without an account as well.
	if _, err := hold.ExecContext(t.Context(), "LOCK TABLE users IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{"owner@example.com", "nobody@example.com"} {
		begun := time.Now()
		if status, _, answer := test.begin(email); status != 200 || time.Since(begun) > time.Second {
			t.Errorf("%s: %d %s after %s", email, status, answer, time.Since(begun))
		}
	}
	test.mail("owner@example.com")
	// More mails than there are workers, each of which waits for the database.
	for range 8 {
		test.redis.FlushAll()
		if status, _, answer := test.begin("owner@example.com"); status != 200 {
			t.Fatalf("begin = %d %s", status, answer)
		}
	}
	test.kratos.Lock()
	test.kratos.identities[newcomer].email = "late@example.com"
	test.kratos.Unlock()
	if status, _, answer := test.begin("late@example.com"); status != 200 {
		t.Fatalf("begin = %d %s", status, answer)
	}
	// Every mail before this one holds up a worker for recordLookupTimeout.
	for deadline := time.After(3*recordLookupTimeout + 5*time.Second); ; {
		select {
		case mail := <-test.mails:
			if mail.address == "late@example.com" {
				return
			}
		case <-deadline:
			t.Fatal("the last mail still waits for the records of those before")
		}
	}
}
