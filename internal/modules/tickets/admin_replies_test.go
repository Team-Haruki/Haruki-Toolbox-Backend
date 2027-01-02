package tickets

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/hook"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"entgo.io/ent"
	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/DATA-DOG/go-sqlmock"
)

// What the check announces is what the reply does, and a ticket is left as the
// admin pages leave it.
func TestRepliesSetTheStatusThatTheCheckAnnounces(t *testing.T) {
	client := newTicketServiceTestClient(t)
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	earlier := now.Add(-time.Hour)
	replies := NewAdminReplies(NewService(client, func() time.Time { return now }), nil, NotificationConfig{})
	for _, tc := range []struct {
		before, set, after ticket.Status
		event              string
	}{
		{ticket.StatusOpen, "", ticket.StatusPendingUser, ""},
		{ticket.StatusPendingAdmin, "", ticket.StatusPendingUser, ""},
		{ticket.StatusResolved, "", ticket.StatusPendingUser, ""},
		{ticket.StatusClosed, "", ticket.StatusClosed, ""},
		{ticket.StatusPendingAdmin, ticket.StatusResolved, ticket.StatusResolved, "Status changed: Pending admin -> Resolved"},
		{ticket.StatusPendingAdmin, ticket.StatusClosed, ticket.StatusClosed, "Status changed: Pending admin -> Closed"},
		{ticket.StatusClosed, ticket.StatusResolved, ticket.StatusResolved, "Status changed: Closed -> Resolved"},
		{ticket.StatusClosed, ticket.StatusClosed, ticket.StatusClosed, ""},
	} {
		name := string(tc.before + "+" + tc.set)
		row := seedServiceTicket(t, client, "TK-"+name, tc.before)
		if tc.before == ticket.StatusClosed {
			row = row.Update().SetClosedAt(earlier).SaveX(t.Context())
		}
		question := client.TicketMessage.Create().SetTicketID(row.ID).SetMessage("question").SetCreatedAt(earlier).SaveX(t.Context())
		reply := adminReply("  an answer\n", false)
		reply.Status, reply.ExpectedLastMessageID = tc.set, question.ID

		before, after, err := replies.CheckAgentReply(t.Context(), row.TicketID, reply)
		if err != nil || before != tc.before || after != tc.after {
			t.Errorf("%s: the check says %q, %q, %v", name, before, after, err)
		}
		if got := row.QueryMessages().CountX(t.Context()); got != 1 {
			t.Fatalf("%s: the check wrote %d messages", name, got-1)
		}
		message, status, err := replies.SendAgentReply(t.Context(), row.TicketID, reply)
		if err != nil || status != tc.after || message.Message != "an answer" || !message.ViaAgent || message.Internal || *message.SenderUserID != "admin-1" {
			t.Fatalf("%s: %+v, %q, %v", name, message, status, err)
		}
		row = client.Ticket.GetX(t.Context(), row.ID)
		closed := tc.after == ticket.StatusClosed
		if row.Status != tc.after || (row.ClosedAt != nil) != closed || closed && tc.before == ticket.StatusClosed && !row.ClosedAt.Equal(earlier) {
			t.Errorf("%s: ticket = %q, closed at %v", name, row.Status, row.ClosedAt)
		}
		events := row.QueryMessages().Where(ticketmessage.SenderRoleEQ(ticketmessage.SenderRoleSystem)).AllX(t.Context())
		if tc.event == "" && len(events) != 0 || tc.event != "" && (len(events) != 1 || events[0].Message != tc.event) {
			t.Errorf("%s: events = %v", name, events)
		}
	}
}

func TestRepliesToAnotherStateOfTheTicketAreNotStored(t *testing.T) {
	client := newTicketServiceTestClient(t)
	replies := NewAdminReplies(NewService(client, nil), nil, NotificationConfig{})
	row := seedServiceTicket(t, client, "TK-CHANGED", ticket.StatusPendingAdmin)
	reply := adminReply("an answer", false)
	reply.Status = ticket.StatusResolved
	refused := func(what string) {
		t.Helper()
		before, messages := client.Ticket.GetX(t.Context(), row.ID), row.QueryMessages().CountX(t.Context())
		if status, _, err := replies.CheckAgentReply(t.Context(), row.TicketID, reply); !errors.Is(err, adminCoreModule.ErrTicketChanged) || status != ticket.StatusPendingAdmin {
			t.Errorf("%s: the check says %q, %v", what, status, err)
		}
		if _, _, err := replies.SendAgentReply(t.Context(), row.TicketID, reply); !errors.Is(err, adminCoreModule.ErrTicketChanged) {
			t.Errorf("%s: %v", what, err)
		}
		if after := client.Ticket.GetX(t.Context(), row.ID); after.Status != before.Status || !after.UpdatedAt.Equal(before.UpdatedAt) || row.QueryMessages().CountX(t.Context()) != messages {
			t.Fatalf("%s: a refused reply changed the ticket", what)
		}
	}
	reply.ExpectedLastMessageID = 1
	refused("no message at all")
	question := client.TicketMessage.Create().SetTicketID(row.ID).SetMessage("question").SaveX(t.Context())
	reply.ExpectedLastMessageID = question.ID
	client.TicketMessage.Create().SetTicketID(row.ID).SetMessage("one more thing").ExecX(t.Context())
	refused("another question")
	reply.ExpectedLastMessageID = client.TicketMessage.Create().SetTicketID(row.ID).SetSenderRole(ticketmessage.SenderRoleAdmin).SetInternal(true).SetMessage("a note").SaveX(t.Context()).ID
	if _, _, err := replies.SendAgentReply(t.Context(), row.TicketID, reply); err != nil {
		t.Fatalf("an internal note is a last message too: %v", err)
	}
}

func TestTheReplyAndItsStatusAreStoredTogether(t *testing.T) {
	client := newTicketServiceTestClient(t)
	broken := errors.New("broken")
	client.Ticket.Use(hook.On(func(ent.Mutator) ent.Mutator {
		return hook.TicketFunc(func(context.Context, *postgresql.TicketMutation) (postgresql.Value, error) { return nil, broken })
	}, postgresql.OpUpdateOne))
	row := seedServiceTicket(t, client, "TK-TOGETHER", ticket.StatusOpen)
	reply := adminReply("an answer", false)
	reply.Status = ticket.StatusResolved
	if _, _, err := NewAdminReplies(NewService(client, nil), nil, NotificationConfig{}).SendAgentReply(t.Context(), row.TicketID, reply); !errors.Is(err, ErrPersistTicketStatus) {
		t.Fatalf("err = %v", err)
	}
	if n := row.QueryMessages().CountX(t.Context()); n != 0 {
		t.Fatalf("%d messages without their status", n)
	}
}

// Whoever became a super administrator a moment ago has no tickets for the agent.
func TestAgentsDoNotAnswerSuperAdministrators(t *testing.T) {
	client := newTicketServiceTestClient(t)
	replies := NewAdminReplies(NewService(client, nil), nil, NotificationConfig{})
	row := seedServiceTicket(t, client, "TK-PROMOTED", ticket.StatusOpen)
	client.User.Create().SetID("user-1").SetName("x").SetEmail("x@example.test").SetRole(userSchema.RoleSuperAdmin).ExecX(t.Context())
	reply := adminReply("an answer", false)
	reply.ActorRole = adminCoreModule.RoleSuperAdmin
	if _, _, err := replies.CheckAgentReply(t.Context(), row.TicketID, reply); !postgresql.IsNotFound(err) {
		t.Errorf("check: %v", err)
	}
	if _, _, err := replies.SendAgentReply(t.Context(), row.TicketID, reply); !postgresql.IsNotFound(err) {
		t.Errorf("send: %v", err)
	}
	reply.ViaAgent = true
	if _, _, err := replies.Reply(t.Context(), row, reply); !postgresql.IsNotFound(err) { // found before the promotion
		t.Errorf("under the lock: %v", err)
	}
	reply.ViaAgent = false
	if _, _, err := replies.Reply(t.Context(), row, reply); err != nil {
		t.Errorf("in the admin pages: %v", err)
	}
}

func TestRepliesWithoutAMailAreNotStored(t *testing.T) {
	client := newTicketServiceTestClient(t)
	client.User.Create().SetID("user-1").SetName("x").SetEmail("user@example.test").ExecX(t.Context())
	row := seedServiceTicket(t, client, "TK-MAIL", ticket.StatusOpen)
	replies := NewAdminReplies(NewService(client, nil), new(harukiSMTP.HarukiSMTPClient), NotificationConfig{})
	sent := make(chan harukiSMTP.Message, 1)
	replies.mail = mailFunc(func(to []string, message harukiSMTP.Message, _ string) error {
		if len(to) != 1 || to[0] != "user@example.test" {
			t.Errorf("mail to %q", to)
		}
		sent <- message
		return nil
	})
	var places []*mailnotify.Reservation
	for place := mailnotify.ReserveTicket(); place != nil; place = mailnotify.ReserveTicket() {
		places = append(places, place)
	}
	reply := adminReply("an answer", false)
	reply.Status = ticket.StatusResolved
	if _, _, err := replies.SendAgentReply(t.Context(), row.TicketID, reply); !errors.Is(err, ErrMailQueueFull) || row.QueryMessages().CountX(t.Context()) != 0 {
		t.Errorf("without a place in the queue: %v", err)
	}
	for _, place := range places {
		place.Cancel()
	}
	if _, _, err := replies.SendAgentReply(t.Context(), row.TicketID, reply); err != nil {
		t.Fatal(err)
	}
	select {
	case message := <-sent:
		if !strings.Contains(message.Text, "an answer") || !strings.Contains(message.Text, "已解决") {
			t.Errorf("mail = %s", message.Text)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no mail")
	}
}

type mailFunc func(to []string, message harukiSMTP.Message, displayName string) error

func (f mailFunc) SendMessage(to []string, message harukiSMTP.Message, displayName string) error {
	return f(to, message, displayName)
}

// Only a commit without an answer leaves a doubt.
func TestLostCommitIsNotCalledAFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		unknown bool
		expect  func(sqlmock.Sqlmock)
	}{
		{"insert", false, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(`INSERT INTO "ticket_messages"`).WillReturnError(errors.New("connection reset"))
			mock.ExpectRollback()
		}},
		{"commit", true, func(mock sqlmock.Sqlmock) {
			mock.ExpectQuery(`INSERT INTO "ticket_messages"`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(7))
			mock.ExpectCommit().WillReturnError(errors.New("connection reset"))
		}},
	} {
		db, mock, err := sqlmock.New()
		if err != nil {
			t.Fatal(err)
		}
		client := postgresql.NewClient(postgresql.Driver(entsql.OpenDB(dialect.Postgres, db)))
		mock.ExpectBegin()
		mock.ExpectQuery(`FOR UPDATE`).WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(42))
		mock.ExpectQuery(`SELECT .* FROM "tickets"`).WillReturnRows(sqlmock.NewRows([]string{"id", "status"}).AddRow(42, "closed"))
		tc.expect(mock)
		_, _, err = NewService(client, nil).AppendAdminMessage(t.Context(), &postgresql.Ticket{ID: 42}, adminReply("an answer", false))
		if err == nil || errors.Is(err, adminCoreModule.ErrTicketReplyUnknown) != tc.unknown {
			t.Errorf("%s: %v", tc.name, err)
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Errorf("%s: %v", tc.name, err)
		}
		_ = client.Close()
	}
}
