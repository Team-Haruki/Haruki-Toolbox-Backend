package tickets

import (
	"testing"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	_ "github.com/mattn/go-sqlite3"
)

func TestLoadLatestMessages(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:latest-messages?mode=memory&cache=shared&_fk=1")
	ctx := t.Context()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for id, role := range map[string]userSchema.Role{"user": userSchema.RoleUser, "super": userSchema.RoleSuperAdmin} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").SetRole(role).ExecX(ctx)
	}
	var rows []*postgresql.Ticket
	for _, id := range []string{"a", "b", "empty"} {
		row := db.Ticket.Create().SetTicketID(id).SetCreatorUserID("user").SetSubject("s").SaveX(ctx)
		rows = append(rows, row)
		if id == "empty" {
			continue
		}
		// The second and the third were written at the same time: the later ID is
		// the later message. Only super administrators may see the last one.
		for i, text := range []string{"first", "second", "third", "note"} {
			create := db.TicketMessage.Create().SetTicketID(row.ID).SetMessage(id + " " + text).SetCreatedAt(now.Add(time.Duration(min(i, 1)+i/3) * time.Minute)).
				SetSenderRole(ticketmessage.SenderRoleUser).SetSenderUserID("user")
			if text == "note" {
				create.SetSenderRole(ticketmessage.SenderRoleAdmin).SetSenderUserID("super").SetInternal(true)
			}
			create.ExecX(ctx)
		}
	}

	for role, want := range map[string]string{adminCoreModule.RoleAdmin: " third", adminCoreModule.RoleSuperAdmin: " note"} {
		for _, row := range rows {
			row.Edges.Messages = nil
		}
		if err := LoadLatestMessages(ctx, db, role, rows...); err != nil {
			t.Fatal(err)
		}
		for _, row := range rows[:2] {
			if messages := row.Edges.Messages; len(messages) != 1 || messages[0].Message != row.TicketID+want {
				t.Errorf("%s: messages of %s = %v, want %q", role, row.TicketID, messages, row.TicketID+want)
			}
		}
		if len(rows[2].Edges.Messages) != 0 {
			t.Errorf("%s: a ticket without messages got %v", role, rows[2].Edges.Messages)
		}
	}

	if err := LoadLatestMessages(ctx, db, adminCoreModule.RoleAdmin); err != nil {
		t.Errorf("no tickets: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if LoadLatestMessages(ctx, db, adminCoreModule.RoleAdmin, rows...) == nil {
		t.Error("no error from a closed database")
	}
}
