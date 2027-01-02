package tickets

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"unsafe"

	platformIdentity "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/identity"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailtemplate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	_ "github.com/mattn/go-sqlite3"
)

type recordingMailSender struct {
	calls []recordedMail
	err   error
}

// recipients lists who got a mail, one mail after the other.
func (s *recordingMailSender) recipients() string {
	var all []string
	for _, call := range s.calls {
		all = append(all, strings.Join(call.to, " and "))
	}
	return strings.Join(all, ",")
}

type recordedMail struct {
	to          []string
	subject     string
	body        string
	text        string
	displayName string
}

func (s *recordingMailSender) SendMessage(to []string, msg harukiSMTP.Message, displayName string) error {
	s.calls = append(s.calls, recordedMail{append([]string(nil), to...), msg.Subject, msg.HTML, msg.Text, displayName})
	return s.err
}

func newTicketNotificationTestClient(t *testing.T) *postgresql.Client {
	t.Helper()
	client := enttest.Open(t, "sqlite3", "file:ticket-notification-domain-test?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = client.Close() })
	return client
}

func seedTicketNotificationUser(t *testing.T, client *postgresql.Client, id, email string, role userSchema.Role, enabled, banned bool) {
	t.Helper()
	if _, err := client.User.Create().SetID(id).SetName(id).SetEmail(email).SetRole(role).
		SetTicketEmailNotificationsEnabled(enabled).SetBanned(banned).Save(t.Context()); err != nil {
		t.Fatalf("seed %s: %v", id, err)
	}
}

func TestBuildEventUsesInjectedConfigAndClonesAsyncStrings(t *testing.T) {
	actorBytes := []byte("actor-1")
	messageBytes := []byte("request message")
	publicIDBytes := []byte("TK-CLONE")
	actor := unsafe.String(unsafe.SliceData(actorBytes), len(actorBytes))
	message := unsafe.String(unsafe.SliceData(messageBytes), len(messageBytes))
	publicID := unsafe.String(unsafe.SliceData(publicIDBytes), len(publicIDBytes))

	event := BuildEvent(&postgresql.Ticket{
		TicketID:      publicID,
		CreatorUserID: "user-1",
		Subject:       "Subject",
		Status:        ticket.StatusOpen,
	}, actor, message, &recordingMailSender{}, NotificationConfig{
		FrontendURL: "https://injected.example",
		DetailPath:  "/support/tickets",
		DisplayName: "Injected Sender",
	})

	actorBytes[0] = 'X'
	messageBytes[0] = 'X'
	publicIDBytes[0] = 'X'
	if event.ActorUserID != "actor-1" || event.Message != "request message" || event.Ticket.PublicID != "TK-CLONE" {
		t.Fatalf("event retained aliased request strings: %#v", event)
	}
	if event.FrontendURL != "https://injected.example" || event.DetailPath != "/support/tickets" || event.DisplayName != "Injected Sender" {
		t.Fatalf("notification config = %#v", event)
	}
}

func TestNotifyAdminsOfNewTicketSelectsEnabledAdmins(t *testing.T) {
	client := newTicketNotificationTestClient(t)
	seedTicketNotificationUser(t, client, "creator", "creator@example.com", userSchema.RoleUser, false, false)
	seedTicketNotificationUser(t, client, "admin-1", "Admin1@Example.com", userSchema.RoleAdmin, true, false)
	seedTicketNotificationUser(t, client, "admin-2", "admin2@example.com", userSchema.RoleSuperAdmin, true, false)
	seedTicketNotificationUser(t, client, "admin-off", "off@example.com", userSchema.RoleAdmin, false, false)
	seedTicketNotificationUser(t, client, "admin-banned", "banned@example.com", userSchema.RoleSuperAdmin, true, true)

	sender := &recordingMailSender{}
	client.Ticket.Create().SetTicketID("TK-1").SetCreatorUserID("creator").SetSubject("Upload failed").ExecX(t.Context())
	NotifyAdminsOfNewTicket(context.Background(), client, Event{
		Ticket:      TicketContext{PublicID: "TK-1", CreatorUserID: "creator", Subject: "Upload failed", Status: ticket.StatusOpen},
		ActorUserID: "creator",
		Message:     "first line\nsecond line",
		FrontendURL: "https://haruki.example",
		DetailPath:  "/tickets",
		MailSender:  sender,
		DisplayName: "Haruki",
	})
	if sender.recipients() != "admin1@example.com,admin2@example.com" {
		t.Fatalf("mail calls = %#v", sender.calls)
	}
	if !strings.Contains(sender.calls[0].body, "https://haruki.example/tickets/TK-1") {
		t.Fatalf("body = %q", sender.calls[0].body)
	}
	if !strings.Contains(sender.calls[0].text, "https://haruki.example/tickets/TK-1") || !strings.Contains(sender.calls[0].text, "first line second line") {
		t.Fatalf("text = %q", sender.calls[0].text)
	}
	if sender.calls[0].subject != "新工单：TK-1 Upload failed | Haruki 工具箱" || sender.calls[0].displayName != "Haruki" {
		t.Fatalf("subject = %q, displayName = %q", sender.calls[0].subject, sender.calls[0].displayName)
	}
}

func TestNotifyAdminsOfUserReplySelectsEnabledAdmins(t *testing.T) {
	client := newTicketNotificationTestClient(t)
	seedTicketNotificationUser(t, client, "creator", "creator@example.com", userSchema.RoleUser, false, false)
	seedTicketNotificationUser(t, client, "assigned-admin", "assigned@example.com", userSchema.RoleAdmin, true, false)
	seedTicketNotificationUser(t, client, "other-admin", "other@example.com", userSchema.RoleAdmin, true, false)
	seedTicketNotificationUser(t, client, "admin-off", "off@example.com", userSchema.RoleAdmin, false, false)

	sender := &recordingMailSender{}
	client.Ticket.Create().SetTicketID("TK-2").SetCreatorUserID("creator").SetSubject("Need help").SetAssigneeAdminID("assigned-admin").ExecX(t.Context())
	NotifyAdminsOfUserReply(context.Background(), client, Event{
		Ticket: TicketContext{
			PublicID:        "TK-2",
			CreatorUserID:   "creator",
			Subject:         "Need help",
			Status:          ticket.StatusPendingAdmin,
			AssigneeAdminID: "assigned-admin",
		},
		ActorUserID: "creator",
		Message:     "hello",
		FrontendURL: "https://haruki.example",
		MailSender:  sender,
	})
	if sender.recipients() != "assigned@example.com,other@example.com" {
		t.Fatalf("mail calls = %#v", sender.calls)
	}
}

func TestNotifyAdminsOfUserReplySkipsDisabledAssignee(t *testing.T) {
	client := newTicketNotificationTestClient(t)
	seedTicketNotificationUser(t, client, "creator", "creator@example.com", userSchema.RoleUser, false, false)
	seedTicketNotificationUser(t, client, "assigned-admin", "assigned@example.com", userSchema.RoleAdmin, false, false)
	seedTicketNotificationUser(t, client, "other-admin", "other@example.com", userSchema.RoleAdmin, true, false)

	sender := &recordingMailSender{}
	client.Ticket.Create().SetTicketID("TK-3").SetCreatorUserID("creator").SetSubject("fixture").SetAssigneeAdminID("assigned-admin").ExecX(t.Context())
	NotifyAdminsOfUserReply(context.Background(), client, Event{
		Ticket:      TicketContext{PublicID: "TK-3", CreatorUserID: "creator", Status: ticket.StatusPendingAdmin, AssigneeAdminID: "assigned-admin"},
		ActorUserID: "creator",
		Message:     "hello",
		MailSender:  sender,
	})
	if len(sender.calls) != 1 || strings.Join(sender.calls[0].to, ",") != "other@example.com" {
		t.Fatalf("mail calls = %#v", sender.calls)
	}
}

func TestNotifyUserOfAdminReplySendsEscapedMailToCreator(t *testing.T) {
	client := newTicketNotificationTestClient(t)
	seedTicketNotificationUser(t, client, "creator", "Creator@Example.com", userSchema.RoleUser, false, false)
	seedTicketNotificationUser(t, client, "admin-1", "admin@example.com", userSchema.RoleAdmin, true, false)

	sender := &recordingMailSender{}
	NotifyUserOfAdminReply(context.Background(), client, Event{
		Ticket:      TicketContext{PublicID: "TK-4", CreatorUserID: "creator", Subject: "Question", Status: ticket.StatusPendingUser},
		ActorUserID: "admin-1",
		Message:     " fixed <b>maybe</b> ",
		FrontendURL: "https://haruki.example/",
		MailSender:  sender,
	})
	if len(sender.calls) != 1 || strings.Join(sender.calls[0].to, ",") != "creator@example.com" {
		t.Fatalf("mail calls = %#v", sender.calls)
	}
	if !strings.Contains(sender.calls[0].body, "fixed &lt;b&gt;maybe&lt;/b&gt;") {
		t.Fatalf("body = %q", sender.calls[0].body)
	}
	if sender.calls[0].subject != "工单有新回复：TK-4 Question | Haruki 工具箱" {
		t.Fatalf("subject = %q", sender.calls[0].subject)
	}
}

// Support sees what became of a mail about a reply, and nothing of the mail.
func TestMailsAboutRepliesAreRecorded(t *testing.T) {
	client := newTicketNotificationTestClient(t)
	seedTicketNotificationUser(t, client, "creator", "creator@example.com", userSchema.RoleUser, false, false)
	seedTicketNotificationUser(t, client, "no-address", platformIdentity.UnconfirmedEmail("no-address"), userSchema.RoleUser, false, false)
	seedTicketNotificationUser(t, client, "admin-1", "admin@example.com", userSchema.RoleAdmin, true, false)
	client.Ticket.Create().SetTicketID("TK-6").SetCreatorUserID("creator").SetSubject("fixture").ExecX(t.Context())
	sender := &recordingMailSender{}
	event := Event{
		Ticket:     TicketContext{PublicID: "TK-6", CreatorUserID: "creator", Subject: "Private subject"},
		Message:    "private words",
		MailSender: sender,
	}
	for _, sender.err = range []error{nil, fmt.Errorf("%w: creator@example.com", harukiSMTP.ErrRecipientRefused), errors.New("no reply for creator@example.com")} {
		NotifyUserOfAdminReply(t.Context(), client, event)
	}
	sent := len(sender.calls)
	event.Ticket.CreatorUserID = "no-address"
	NotifyUserOfAdminReply(t.Context(), client, event)
	if sent != 3 || len(sender.calls) != sent {
		t.Fatalf("mails to %s, and nobody has the last address", sender.recipients())
	}
	event.Ticket.CreatorUserID = "creator"
	NotifyAdminsOfNewTicket(t.Context(), client, event) // is of no interest here

	var got []string
	for _, entry := range client.SystemLog.Query().Order(systemlog.ByID()).AllX(t.Context()) {
		if text := entry.String(); strings.Contains(text, "@") || strings.Contains(strings.ToLower(text), "private") || strings.Contains(text, "TK-6") {
			t.Errorf("the entry tells of the mail: %s", text)
		}
		got = append(got, fmt.Sprintf("%s %s %s %s", *entry.TargetID, entry.Action, entry.Result, entry.Metadata["reason"]))
	}
	want := []string{"creator mail.ticket_reply success ok", "creator mail.ticket_reply failure mailbox_refused", "creator mail.ticket_reply failure mail_failed"}
	if !slices.Equal(got, want) {
		t.Errorf("entries = %q, want %q", got, want)
	}
}

func TestTicketNotificationSendFailureDoesNotStopTheOthers(t *testing.T) {
	client := newTicketNotificationTestClient(t)
	seedTicketNotificationUser(t, client, "creator", "creator@example.com", userSchema.RoleUser, false, false)
	seedTicketNotificationUser(t, client, "admin-1", "admin@example.com", userSchema.RoleAdmin, true, false)
	seedTicketNotificationUser(t, client, "admin-2", "admin2@example.com", userSchema.RoleAdmin, true, false)
	sender := &recordingMailSender{err: errors.New("mailbox refused")}
	client.Ticket.Create().SetTicketID("TK-5").SetCreatorUserID("creator").SetSubject("fixture").ExecX(t.Context())
	event := Event{
		Ticket:      TicketContext{PublicID: "TK-5", CreatorUserID: "creator", Status: ticket.StatusOpen},
		ActorUserID: "creator",
		MailSender:  sender,
	}
	NotifyAdminsOfNewTicket(context.Background(), client, event)
	if sender.recipients() != "admin@example.com,admin2@example.com" {
		t.Fatalf("mails to %s", sender.recipients())
	}
	// The time of the job is over.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	sender.calls = nil
	sendTicketMail(ctx, event, []string{"admin@example.com"}, mailtemplate.TicketCreated)
	if len(sender.calls) != 0 {
		t.Fatalf("mails after the end: %s", sender.recipients())
	}
}

func TestTicketMailAudienceFollowsPersistedSuperAdminParticipation(t *testing.T) {
	client := newTicketNotificationTestClient(t)
	seedTicketNotificationUser(t, client, "creator", "creator@example.com", userSchema.RoleUser, false, false)
	seedTicketNotificationUser(t, client, "admin", "admin@example.com", userSchema.RoleAdmin, true, false)
	seedTicketNotificationUser(t, client, "super", "super@example.com", userSchema.RoleSuperAdmin, true, false)
	for _, tc := range []struct{ name, creator, assignee string }{
		{name: "protected creator", creator: "super"},
		{name: "protected assignee", creator: "creator", assignee: "super"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := client.Ticket.Create().SetTicketID(tc.name).SetCreatorUserID(tc.creator).SetSubject("support fixture").SaveX(t.Context())
			if tc.assignee != "" {
				client.Ticket.UpdateOneID(row.ID).SetAssigneeAdminID(tc.assignee).ExecX(t.Context())
			}
			sender := &recordingMailSender{}
			// The job might have been queued before assignment changed.
			NotifyAdminsOfUserReply(t.Context(), client, BuildEvent(row, "sender", "ticket update", sender, NotificationConfig{}))
			if len(sender.calls) != 1 || strings.Join(sender.calls[0].to, ",") != "super@example.com" {
				t.Fatalf("recipients = %#v", sender.calls)
			}
		})
	}
}
