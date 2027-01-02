package mailnotify

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	entsql "entgo.io/ent/dialect/sql"
	_ "github.com/lib/pq"
)

func TestRecord(t *testing.T) {
	db, err := sql.Open("postgres", pgtest.Schema(t, "ADMIN_AGENT_TEST_PG"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	client := postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", db)))
	if err := client.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	over, cancel := context.WithCancel(t.Context())
	cancel() // as after a mail that took all the time of its request
	for _, tt := range []struct {
		failed error
		result systemlog.Result
		reason string
	}{
		{nil, systemlog.ResultSuccess, ReasonAccepted},
		{fmt.Errorf("%w: 550 somebody@example.test", smtp.ErrRecipientRefused), systemlog.ResultFailure, ReasonMailboxRefused},
		{errors.New("no reply for somebody@example.test"), systemlog.ResultFailure, ReasonFailed},
	} {
		begun := time.Now().Add(-time.Second)
		Record(over, client, "alice", RecordTicketReply, tt.failed)
		row := client.SystemLog.Query().Order(postgresql.Desc("id")).FirstX(t.Context())
		if row.Result != tt.result || row.Metadata["reason"] != tt.reason || len(row.Metadata) != 1 || row.Action != "mail.ticket_reply" ||
			row.ActorType != systemlog.ActorTypeSystem || *row.TargetType != "user" || *row.TargetID != "alice" || row.EventTime.Before(begun) {
			t.Errorf("%v: %v", tt.failed, row)
		}
		if strings.Contains(row.String(), "@") {
			t.Errorf("the entry has an address: %v", row)
		}
	}
	Record(t.Context(), nil, "alice", RecordTicketReply, nil)
	Record(t.Context(), client, "", RecordTicketReply, nil)
	if count := client.SystemLog.Query().CountX(t.Context()); count != 3 {
		t.Errorf("%d entries", count)
	}

	lock, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lock.Rollback() }()
	if _, err := lock.ExecContext(t.Context(), "LOCK TABLE system_logs IN ACCESS EXCLUSIVE MODE"); err != nil {
		t.Fatal(err)
	}
	begun := time.Now()
	if Record(t.Context(), client, "alice", RecordTicketReply, nil); time.Since(begun) > recordTimeout+2*time.Second {
		t.Errorf("a database that hangs held it up for %s", time.Since(begun))
	}
}
