package adminagent

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	ticketsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/tickets"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/adminagenttoken"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"github.com/gofiber/fiber/v3"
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

// eagerReplies reply whatever the last message of the ticket is, and take a while.
type eagerReplies struct{ TicketReplier }

func (r eagerReplies) SendAgentReply(ctx context.Context, ticketID string, reply adminCoreModule.TicketReply) (*postgresql.TicketMessage, ticket.Status, error) {
	time.Sleep(20 * time.Millisecond)
	reply.ExpectedLastMessageID = 0
	return r.TicketReplier.SendAgentReply(ctx, ticketID, reply)
}

// A client that calls again before it has the answer, at two instances of the
// backend.
func TestSimultaneousCallsSendABatchOnce(t *testing.T) {
	dsn := pgtest.Schema(t, postgresDSN)
	db := openPostgres(t, dsn)
	if err := db.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	f := newFixtureWith(t, db)
	_, token := f.token("root", ScopeTicketsReply)
	batch := f.questions(5)
	apps := []*fiber.App{f.app, fiber.New()}
	for i, app := range apps {
		if i > 0 {
			db = openPostgres(t, dsn)
		}
		helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{Router: app, DBManager: &database.HarukiToolboxDBManager{DB: db, Redis: f.helper.DBManager.Redis}}
		replies := eagerReplies{ticketsModule.NewAdminReplies(ticketsModule.NewService(db, nil), nil, ticketsModule.NotificationConfig{})}
		registerMCP(helper, newTokenService(helper, f.tokens.config), newAgentServer(helper, f.tokens.config, nil, replies, nil, time.Now))
	}
	body := toolCallBody("ticket_replies_send", document(t, repliesSendInput{CheckID: f.check(token, batch...).CheckID, Replies: batch}))

	answers := make(chan string, 8)
	var group sync.WaitGroup
	for i := range cap(answers) {
		group.Go(func() {
			resp, err := apps[i%len(apps)].Test(mcpRequest(token, strings.NewReader(body)), fiber.TestConfig{Timeout: 30 * time.Second})
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			answer, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Error(err)
			}
			answers <- string(answer)
		})
	}
	group.Wait()
	close(answers)
	seen := make(map[string]int)
	for answer := range answers {
		seen[answer]++
	}
	if len(seen) != 2 { // the first, and the repetitions
		t.Errorf("%d different answers: %v", len(seen), seen)
	}
	for answer, times := range seen {
		if repeated := strings.Contains(answer, `\"repeated\":true`); strings.Count(answer, `\"result\":\"sent\"`) != len(batch) || repeated != (times > 1) {
			t.Errorf("%d times %s", times, answer)
		}
	}
	for _, reply := range batch {
		if n := len(f.agentMessages(reply.TicketID)); n != 1 {
			t.Errorf("%s has %d replies", reply.TicketID, n)
		}
	}
}

// The user writes while the reply is on its way.
func TestAReplyThatWaitsForTheTicketSeesItsNewMessage(t *testing.T) {
	f := newPostgresFixture(t)
	f.serveAgent(fakeSignIns{})
	_, token := f.token("root", ScopeTicketsReply)
	batch := f.questions(2)
	batch[0].Status = "closed"
	id := f.check(token, batch...).CheckID

	tx, err := f.db.Tx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	row := f.db.Ticket.Query().Where(ticket.TicketID(batch[0].TicketID)).OnlyX(t.Context())
	if _, err := ticketsModule.LockAdminTicket(t.Context(), tx, row.ID, adminCoreModule.RoleSuperAdmin); err != nil {
		t.Fatal(err)
	}
	tx.TicketMessage.Create().SetTicketID(row.ID).SetMessage("it works now").ExecX(t.Context())
	done := make(chan error, 1)
	go func() {
		defer close(done)
		for range 1000 { // until the reply waits for the ticket
			var waiting int
			err := f.db.SQLDB().QueryRowContext(t.Context(), `SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%"tickets"%FOR UPDATE%'`).Scan(&waiting)
			if err != nil {
				done <- err
				break
			}
			if waiting > 0 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := tx.Commit(); err != nil {
			done <- err
		}
	}()
	sent := f.sendBatch(token, id, batch...)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(results(sent.Replies), []string{"changed", "sent"}) {
		t.Fatalf("sent = %+v", sent)
	}
	if n := len(f.agentMessages(batch[0].TicketID)); n != 0 || f.status(batch[0].TicketID) != ticket.StatusPendingAdmin {
		t.Fatalf("%d replies, status %q", n, f.status(batch[0].TicketID))
	}
}
