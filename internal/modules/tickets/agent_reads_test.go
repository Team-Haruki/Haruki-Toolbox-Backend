package tickets

import (
	"slices"
	"testing"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	_ "github.com/mattn/go-sqlite3"
)

// The agent sees what its administrator may see, and no ticket that a super
// administrator has opened.
func TestAgentReadsFollowTheVisibilityOfAdministrators(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:agent-reads?mode=memory&cache=shared&_fk=1")
	defer func() { _ = db.Close() }()
	ctx := t.Context()
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	for id, role := range map[string]userSchema.Role{"user": userSchema.RoleUser, "admin": userSchema.RoleAdmin, "super": userSchema.RoleSuperAdmin} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").SetRole(role).ExecX(ctx)
	}
	creators := []string{"user", "admin", "super"}
	for i, creator := range creators {
		row := db.Ticket.Create().SetTicketID("TK-" + creator).SetCreatorUserID(creator).SetSubject("s").
			SetCreatedAt(now.Add(time.Duration(i) * time.Minute)).SetUpdatedAt(now.Add(time.Duration(i) * time.Minute)).SaveX(ctx)
		for j, text := range []string{"question", "answer", "note of a super administrator"} {
			create := db.TicketMessage.Create().SetTicketID(row.ID).SetMessage(text).SetCreatedAt(now.Add(time.Duration(j) * time.Second))
			switch j {
			case 0:
				create.SetSenderRole(ticketmessage.SenderRoleUser).SetSenderUserID(creator)
			case 1:
				create.SetSenderRole(ticketmessage.SenderRoleAdmin).SetSenderUserID("admin")
			case 2:
				create.SetSenderRole(ticketmessage.SenderRoleAdmin).SetSenderUserID("super").SetInternal(true)
			}
			create.ExecX(ctx)
		}
	}
	service := NewService(db, nil)
	ids := func(rows []*postgresql.Ticket) (ids []string) {
		for _, row := range rows {
			ids = append(ids, row.TicketID)
		}
		return ids
	}
	for _, role := range []string{adminCoreModule.RoleSuperAdmin, adminCoreModule.RoleAdmin} {
		want := []string{"TK-user", "TK-admin"}
		messages := 3
		if role == adminCoreModule.RoleAdmin {
			messages = 2 // the internal notes of super administrators are not for them
		}
		changed, err := service.AgentTicketChanges(ctx, role, true, time.Time{}, 0, 10)
		if err != nil || !slices.Equal(ids(changed), want) {
			t.Fatalf("%s: changes = %q, %v", role, ids(changed), err)
		}
		for _, row := range changed {
			if len(row.Edges.Messages) != 1 || (row.Edges.Messages[0].Message == "answer") != (messages == 2) {
				t.Errorf("%s: last message of %s = %+v", role, row.TicketID, row.Edges.Messages)
			}
		}
		theirs, err := service.AgentTicketsOf(ctx, role, creators)
		if slices.Reverse(theirs); err != nil || !slices.Equal(ids(theirs), want) {
			t.Errorf("%s: tickets of users = %q, %v", role, ids(theirs), err)
		}
		for _, id := range []string{"TK-user", "TK-admin", "TK-super"} {
			row, older, err := service.AgentTicket(ctx, role, id)
			if id == "TK-super" {
				if !postgresql.IsNotFound(err) {
					t.Errorf("%s reads %s: %v", role, id, err)
				}
				continue
			}
			if err != nil || older || len(row.Edges.Messages) != messages || row.Edges.Messages[0].Message != "question" {
				t.Errorf("%s: %s = %+v, %v", role, id, row, err)
			}
		}
	}
}
