package tickettriage

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/tickettriage"

	_ "github.com/lib/pq"
)

func openPostgres(t *testing.T) *postgresql.Client {
	t.Helper()
	db, err := sql.Open("postgres", pgtest.Schema(t, "HARUKI_TEST_UPLOAD_ANALYTICS_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	client := postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", db)))
	t.Cleanup(func() { _ = client.Close() })
	if err := client.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	return client
}

func TestPostgresTicketIsJudged(t *testing.T) {
	f := newFixture(t, openPostgres(t), answerWith(validAnswer))
	created := f.create(t, "owner", "上传失败", "一直转圈")
	f.sweep(t.Context())
	if row := f.rowOf(t, created); row.State != tickettriage.StateDone || *row.SuggestedAction != actionAsk || len(row.MissingDetails) != 1 {
		t.Errorf("row %v", row)
	}
	f.db.Ticket.DeleteOneID(created.ID).ExecX(t.Context())
	if f.db.TicketTriage.Query().ExistX(t.Context()) {
		t.Error("the judgement outlived its ticket")
	}
}

// Several instances want the same rows at the same time. Each ticket is sent once.
func TestPostgresWorkersShareTheRows(t *testing.T) {
	db := openPostgres(t)
	var mu sync.Mutex
	sent := make(map[string]int)
	f := newFixture(t, db, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		sent[string(raw)]++
		mu.Unlock()
		_, _ = io.WriteString(w, completion(validAnswer))
	})
	f.cfg.perUser, f.cfg.daily = 1000, 1000
	const tickets = 30
	for i := range tickets {
		f.create(t, fmt.Sprint("user", i), fmt.Sprint("主题", i), "一直转圈")
	}
	ctx, stop := context.WithCancel(t.Context())
	var waits []func()
	for range 6 {
		// The instances share nothing but the database and Redis.
		other := New(f.cfg, db, f.redis, f.settings, f.logger)
		other.model = f.model
		waits = append(waits, other.Start(ctx))
	}
	eventually(t, func() bool {
		return !db.TicketTriage.Query().Where(tickettriage.StateEQ(tickettriage.StatePending)).ExistX(t.Context())
	})
	stop()
	for _, wait := range waits {
		wait()
	}
	if len(sent) != tickets || f.calls.Load() != tickets {
		t.Errorf("%d tickets sent in %d requests", len(sent), f.calls.Load())
	}
	for _, row := range db.TicketTriage.Query().AllX(t.Context()) {
		if row.State != tickettriage.StateDone || row.Attempts != 1 {
			t.Errorf("row %v", row)
		}
	}
	if lines := strings.Count(f.log.String(), "ticket triage: ticket="); lines != tickets {
		t.Errorf("%d log lines for %d tickets: %s", lines, tickets, f.log)
	}
}
