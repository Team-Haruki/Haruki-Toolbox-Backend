package adminagent

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/adminagenttoken"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	_ "github.com/lib/pq"
)

const postgresDSN = "ADMIN_AGENT_TEST_PG"

func openPostgres(t *testing.T, dsn string) *postgresql.Client {
	t.Helper()
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", db)))
}

// Two instances of the backend share the database and nothing else.
func TestRacingRequestsMakeTwoTokens(t *testing.T) {
	dsn := pgtest.Schema(t, postgresDSN)
	instances := []*postgresql.Client{openPostgres(t, dsn), openPostgres(t, dsn)}
	if err := instances[0].Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	instances[0].User.Create().SetID("root").SetName("root").SetEmail("root@example.test").SetRole(userSchema.RoleSuperAdmin).ExecX(t.Context())
	config, err := ParseConfig(Settings{Enabled: true, AllowedUserIDs: []string{"root"}})
	if err != nil {
		t.Fatal(err)
	}

	const perInstance = 6
	results := make(chan error, perInstance*len(instances))
	start := make(chan struct{})
	var group sync.WaitGroup
	for _, db := range instances {
		tokens := &tokenService{db: db, config: config, now: time.Now}
		for range perInstance {
			group.Go(func() {
				<-start
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				_, _, err := tokens.create(ctx, "root", "x", []string{"tickets:read"})
				results <- err
			})
		}
	}
	close(start)
	group.Wait()
	close(results)
	made := 0
	for err := range results {
		if err == nil {
			made++
		} else if !errors.Is(err, errTokenLimit) {
			t.Errorf("err = %v, want errTokenLimit", err)
		}
	}
	if stored := instances[0].AdminAgentToken.Query().Where(adminagenttoken.RevokedAtIsNil()).CountX(t.Context()); made != maxActiveTokens || stored != maxActiveTokens {
		t.Fatalf("%d requests succeeded and %d tokens exist, want %d", made, stored, maxActiveTokens)
	}

	// The tokens go with the account.
	instances[1].User.DeleteOneID("root").ExecX(t.Context())
	if n := instances[0].AdminAgentToken.Query().CountX(t.Context()); n != 0 {
		t.Fatalf("%d tokens of a deleted user", n)
	}
}

// A version from before the column shares the database until it is replaced, and
// after a rollback.
func TestOlderVersionsWriteTicketMessages(t *testing.T) {
	db := openPostgres(t, pgtest.Schema(t, postgresDSN))
	if err := db.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	row := db.Ticket.Create().SetTicketID("TK-1").SetCreatorUserID("alice").SetSubject("x").SaveX(t.Context())
	write := func(text string) {
		t.Helper()
		if _, err := db.SQLDB().ExecContext(t.Context(), `INSERT INTO ticket_messages (ticket_id, sender_role, message, internal, created_at)
			VALUES ($1, 'user', $2, false, now())`, row.ID, text); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.SQLDB().ExecContext(t.Context(), `ALTER TABLE ticket_messages DROP COLUMN via_agent`); err != nil {
		t.Fatal(err)
	}
	write("before the column")
	if err := db.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	write("after it")
	if got := db.TicketMessage.Query().Where(ticketmessage.ViaAgent(false)).CountX(t.Context()); got != 2 {
		t.Fatalf("%d messages are not by an agent, want 2", got)
	}
}
