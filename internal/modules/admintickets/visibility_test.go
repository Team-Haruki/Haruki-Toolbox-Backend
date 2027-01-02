package admintickets

import (
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	ticketsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/tickets"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

func newAdminTicketVisibilityTestHelper(t *testing.T) *harukiAPIHelper.HarukiToolboxRouterHelpers {
	t.Helper()

	dbName := strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
	client := enttest.Open(t, "sqlite3", "file:"+dbName+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() {
		_ = client.Close()
	})
	return &harukiAPIHelper.HarukiToolboxRouterHelpers{
		DBManager: &database.HarukiToolboxDBManager{DB: client},
	}
}

func seedAdminTicketVisibilityUser(t *testing.T, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, id, role string) {
	t.Helper()
	if _, err := apiHelper.DBManager.DB.User.Create().
		SetID(id).
		SetName(id).
		SetEmail(id + "@example.com").
		SetRole(userSchema.Role(role)).
		Save(t.Context()); err != nil {
		t.Fatalf("seed user %q: %v", id, err)
	}
}

func seedAdminTicketVisibilityTicket(
	t *testing.T,
	apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers,
	ticketID string,
	creatorUserID string,
	updatedAt time.Time,
) {
	t.Helper()
	if _, err := apiHelper.DBManager.DB.Ticket.Create().
		SetTicketID(ticketID).
		SetCreatorUserID(creatorUserID).
		SetSubject(ticketID).
		SetCreatedAt(updatedAt).
		SetUpdatedAt(updatedAt).
		Save(t.Context()); err != nil {
		t.Fatalf("seed ticket %q: %v", ticketID, err)
	}
}

func newAdminTicketVisibilityTestApp(actorUserID, actorRole string) *fiber.App {
	app := fiber.New(fiber.Config{JSONEncoder: jsoncodec.Marshal, JSONDecoder: jsoncodec.Unmarshal})
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", actorUserID)
		c.Locals("userRole", actorRole)
		return c.Next()
	})
	return app
}

func TestHandleAdminListTicketsScopesCountAndPaginationByCreatorRole(t *testing.T) {
	apiHelper := newAdminTicketVisibilityTestHelper(t)
	seedAdminTicketVisibilityUser(t, apiHelper, "admin-actor", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, apiHelper, "super-actor", adminCoreModule.RoleSuperAdmin)
	seedAdminTicketVisibilityUser(t, apiHelper, "user-creator", adminCoreModule.RoleUser)
	seedAdminTicketVisibilityUser(t, apiHelper, "admin-creator", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, apiHelper, "super-creator", adminCoreModule.RoleSuperAdmin)

	now := time.Now().UTC()
	seedAdminTicketVisibilityTicket(t, apiHelper, "ticket-visible-new", "user-creator", now.Add(3*time.Minute))
	seedAdminTicketVisibilityTicket(t, apiHelper, "ticket-hidden-middle", "super-creator", now.Add(2*time.Minute))
	seedAdminTicketVisibilityTicket(t, apiHelper, "ticket-visible-old", "admin-creator", now.Add(time.Minute))

	t.Run("plain admin excludes super admin tickets before count and pagination", func(t *testing.T) {
		app := newAdminTicketVisibilityTestApp("admin-actor", adminCoreModule.RoleAdmin)
		app.Get("/tickets", handleAdminListTickets(apiHelper))

		resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/tickets?page=2&page_size=1", nil))
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != fiber.StatusOK {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
		}

		var decoded struct {
			UpdatedData adminTicketListResponse `json:"updatedData"`
		}
		if err := json.UnmarshalRead(resp.Body, &decoded); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if decoded.UpdatedData.Total != 2 {
			t.Fatalf("total = %d, want 2", decoded.UpdatedData.Total)
		}
		if decoded.UpdatedData.TotalPages != 2 {
			t.Fatalf("totalPages = %d, want 2", decoded.UpdatedData.TotalPages)
		}
		if len(decoded.UpdatedData.Items) != 1 {
			t.Fatalf("items length = %d, want 1", len(decoded.UpdatedData.Items))
		}
		if got := decoded.UpdatedData.Items[0].TicketID; got != "ticket-visible-old" {
			t.Fatalf("ticket ID = %q, want ticket-visible-old", got)
		}
	})

	t.Run("super admin retains the complete list", func(t *testing.T) {
		app := newAdminTicketVisibilityTestApp("super-actor", adminCoreModule.RoleSuperAdmin)
		app.Get("/tickets", handleAdminListTickets(apiHelper))

		resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/tickets?page=1&page_size=10", nil))
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		defer resp.Body.Close()

		var decoded struct {
			UpdatedData adminTicketListResponse `json:"updatedData"`
		}
		if err := json.UnmarshalRead(resp.Body, &decoded); err != nil {
			t.Fatalf("decode response: %v", err)
		}
		if decoded.UpdatedData.Total != 3 || len(decoded.UpdatedData.Items) != 3 {
			t.Fatalf("total/items = %d/%d, want 3/3", decoded.UpdatedData.Total, len(decoded.UpdatedData.Items))
		}
	})
}

// Each ticket of a page shows its own last message, out of those that the
// administrator may see.
func TestTicketListShowsTheLastMessageOfEveryTicket(t *testing.T) {
	apiHelper := newAdminTicketVisibilityTestHelper(t)
	for id, role := range map[string]string{"admin-actor": adminCoreModule.RoleAdmin, "super-actor": adminCoreModule.RoleSuperAdmin, "user-creator": adminCoreModule.RoleUser} {
		seedAdminTicketVisibilityUser(t, apiHelper, id, role)
	}
	now := time.Now().UTC().Truncate(time.Second)
	db := apiHelper.DBManager.DB
	for _, id := range []string{"ticket-a", "ticket-b", "ticket-c"} {
		seedAdminTicketVisibilityTicket(t, apiHelper, id, "user-creator", now)
		row := db.Ticket.Query().Where(ticket.TicketIDEQ(id)).OnlyX(t.Context())
		for i, sender := range []string{"user-creator", "admin-actor", "super-actor"} {
			role := ticketmessage.SenderRoleAdmin
			if i == 0 {
				role = ticketmessage.SenderRoleUser
			}
			db.TicketMessage.Create().SetTicketID(row.ID).SetSenderUserID(sender).SetSenderRole(role).
				SetMessage(id + " by " + sender).SetCreatedAt(now.Add(time.Duration(i) * time.Minute)).ExecX(t.Context())
		}
	}
	seedAdminTicketVisibilityTicket(t, apiHelper, "ticket-empty", "user-creator", now)

	for actor, want := range map[string]string{"admin-actor": " by admin-actor", "super-actor": " by super-actor"} {
		role := adminCoreModule.RoleAdmin
		if actor == "super-actor" {
			role = adminCoreModule.RoleSuperAdmin
		}
		app := newAdminTicketVisibilityTestApp(actor, role)
		app.Get("/tickets", handleAdminListTickets(apiHelper))
		var decoded struct {
			UpdatedData adminTicketListResponse `json:"updatedData"`
		}
		if err := json.Unmarshal(requestAdminTicketView(t, app, http.MethodGet, "/tickets", "", http.StatusOK), &decoded); err != nil {
			t.Fatal(err)
		}
		if len(decoded.UpdatedData.Items) != 4 {
			t.Fatalf("%s sees %d tickets, want 4", actor, len(decoded.UpdatedData.Items))
		}
		for _, item := range decoded.UpdatedData.Items {
			expected := item.TicketID + want
			if item.TicketID == "ticket-empty" {
				expected = ""
			}
			if item.LastMessagePreview != expected || (item.LastMessageAt == nil) != (expected == "") {
				t.Errorf("%s: last message of %s = %q, want %q", actor, item.TicketID, item.LastMessagePreview, expected)
			}
		}
	}
}

// Working on a ticket changes nothing of the account it comes from.
func TestAdminsWorkOnTicketsOfOtherAdmins(t *testing.T) {
	apiHelper := newAdminTicketVisibilityTestHelper(t)
	for _, id := range []string{"admin-actor", "admin-creator", "admin-assignee"} {
		seedAdminTicketVisibilityUser(t, apiHelper, id, adminCoreModule.RoleAdmin)
	}
	seedAdminTicketVisibilityTicket(t, apiHelper, "ticket-admin", "admin-creator", time.Now().UTC())
	app := newAdminTicketVisibilityTestApp("admin-actor", adminCoreModule.RoleAdmin)
	app.Get("/tickets/:ticket_id", handleAdminGetTicketDetail(apiHelper))
	app.Post("/tickets/:ticket_id/messages", handleAdminAppendTicketMessage(apiHelper, ticketsModule.NotificationConfig{}))
	app.Put("/tickets/:ticket_id/status", handleAdminUpdateTicketStatus(apiHelper))
	app.Put("/tickets/:ticket_id/assign", handleAdminAssignTicket(apiHelper))
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "", ""},
		{http.MethodPost, "/messages", `{"message":"a note","internal":true}`},
		{http.MethodPut, "/status", `{"status":"resolved"}`},
		{http.MethodPut, "/assign", `{"assigneeAdminId":"admin-assignee"}`},
	} {
		req := httptest.NewRequest(tc.method, "/tickets/ticket-admin"+tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != fiber.StatusOK {
			t.Errorf("%s %s = %d", tc.method, tc.path, resp.StatusCode)
		}
	}
	if row := apiHelper.DBManager.DB.Ticket.Query().OnlyX(t.Context()); row.AssigneeAdminID == nil || *row.AssigneeAdminID != "admin-assignee" {
		t.Errorf("assignee = %v", row.AssigneeAdminID)
	}
}

func TestAdminTicketOperationsRejectSuperAdminCreatorForPlainAdmin(t *testing.T) {
	apiHelper := newAdminTicketVisibilityTestHelper(t)
	seedAdminTicketVisibilityUser(t, apiHelper, "admin-actor", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, apiHelper, "admin-target", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, apiHelper, "super-creator", adminCoreModule.RoleSuperAdmin)
	seedAdminTicketVisibilityUser(t, apiHelper, "super-actor", adminCoreModule.RoleSuperAdmin)
	seedAdminTicketVisibilityTicket(t, apiHelper, "ticket-super", "super-creator", time.Now().UTC())

	app := newAdminTicketVisibilityTestApp("admin-actor", adminCoreModule.RoleAdmin)
	app.Get("/tickets/:ticket_id", handleAdminGetTicketDetail(apiHelper))
	app.Post("/tickets/:ticket_id/messages", handleAdminAppendTicketMessage(apiHelper, ticketsModule.NotificationConfig{}))
	app.Put("/tickets/:ticket_id/status", handleAdminUpdateTicketStatus(apiHelper))
	app.Put("/tickets/:ticket_id/assign", handleAdminAssignTicket(apiHelper))

	tests := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "detail", method: http.MethodGet, path: "/tickets/ticket-super"},
		{name: "reply", method: http.MethodPost, path: "/tickets/ticket-super/messages", body: `{"message":"not allowed","internal":true}`},
		{name: "status", method: http.MethodPut, path: "/tickets/ticket-super/status", body: `{"status":"resolved"}`},
		{name: "assign", method: http.MethodPut, path: "/tickets/ticket-super/assign", body: `{"assigneeAdminId":"admin-target"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
			if tt.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			resp, err := app.Test(req)
			if err != nil {
				t.Fatalf("app.Test returned error: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != fiber.StatusNotFound {
				t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusNotFound)
			}
		})
	}

	row, err := apiHelper.DBManager.DB.Ticket.Query().
		Where(ticket.TicketIDEQ("ticket-super")).
		Only(t.Context())
	if err != nil {
		t.Fatalf("query ticket: %v", err)
	}
	if row.Status != ticket.StatusOpen {
		t.Fatalf("status = %q, want %q", row.Status, ticket.StatusOpen)
	}
	if row.AssigneeAdminID != nil {
		t.Fatalf("assignee = %q, want nil", *row.AssigneeAdminID)
	}
	messageCount, err := row.QueryMessages().Count(t.Context())
	if err != nil {
		t.Fatalf("count messages: %v", err)
	}
	if messageCount != 0 {
		t.Fatalf("message count = %d, want 0", messageCount)
	}

	superApp := newAdminTicketVisibilityTestApp("super-actor", adminCoreModule.RoleSuperAdmin)
	superApp.Get("/tickets/:ticket_id", handleAdminGetTicketDetail(apiHelper))
	resp, err := superApp.Test(httptest.NewRequest(http.MethodGet, "/tickets/ticket-super", nil))
	if err != nil {
		t.Fatalf("super admin detail request: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("super admin detail status = %d, want %d", resp.StatusCode, fiber.StatusOK)
	}
}

func TestAdminTicketScopeCoversAssigneeAndMessageAuthors(t *testing.T) {
	helper := newAdminTicketVisibilityTestHelper(t)
	seedAdminTicketVisibilityUser(t, helper, "admin", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, helper, "super", adminCoreModule.RoleSuperAdmin)
	seedAdminTicketVisibilityUser(t, helper, "creator", adminCoreModule.RoleUser)
	db := helper.DBManager.DB
	db.Ticket.Create().SetTicketID("assigned").SetCreatorUserID("creator").SetSubject("fixture").SetAssigneeAdminID("super").ExecX(t.Context())
	note := db.Ticket.Create().SetTicketID("noted").SetCreatorUserID("creator").SetSubject("fixture").SaveX(t.Context())
	db.TicketMessage.Create().SetTicketID(note.ID).SetSenderUserID("super").SetSenderRole(ticketmessage.SenderRoleAdmin).
		SetInternal(true).SetMessage("restricted").ExecX(t.Context())
	app := newAdminTicketVisibilityTestApp("admin", adminCoreModule.RoleAdmin)
	app.Get("/tickets", handleAdminListTickets(helper))
	app.Get("/tickets/:ticket_id", handleAdminGetTicketDetail(helper))
	app.Put("/tickets/:ticket_id/assign", handleAdminAssignTicket(helper))
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/tickets", nil))
	if err != nil {
		t.Fatal(err)
	}
	var list struct {
		UpdatedData adminTicketListResponse `json:"updatedData"`
	}
	err = json.UnmarshalRead(resp.Body, &list)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || list.UpdatedData.Total != 1 || len(list.UpdatedData.Items) != 1 || list.UpdatedData.Items[0].TicketID != "noted" || list.UpdatedData.Items[0].LastMessagePreview != "" {
		t.Fatalf("protected tickets listed: status=%d total=%d err=%v", resp.StatusCode, list.UpdatedData.Total, err)
	}
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/tickets/assigned", ""},
		{http.MethodPut, "/tickets/assigned/assign", `{"assigneeAdminId":null}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s %s: %d", tc.method, tc.path, resp.StatusCode)
		}
	}
	resp, err = app.Test(httptest.NewRequest(http.MethodGet, "/tickets/noted", nil))
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil || resp.StatusCode != http.StatusOK || strings.Contains(string(data), "restricted") || strings.Contains(string(data), `"senderUserId":"super"`) {
		t.Fatalf("visible ticket revealed protected author or note: status=%d err=%v", resp.StatusCode, err)
	}
	assigned := db.Ticket.Query().Where(ticket.TicketIDEQ("assigned")).OnlyX(t.Context())
	if assigned.AssigneeAdminID == nil || *assigned.AssigneeAdminID != "super" {
		t.Fatal("protected assignment was changed")
	}
}

func TestAdminTicketDetailHidesLegacyAssignmentHistoryFromOrdinaryAdmins(t *testing.T) {
	helper := newAdminTicketVisibilityTestHelper(t)
	seedAdminTicketVisibilityUser(t, helper, "admin", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, helper, "super", adminCoreModule.RoleSuperAdmin)
	seedAdminTicketVisibilityUser(t, helper, "creator", adminCoreModule.RoleUser)
	db := helper.DBManager.DB
	row := db.Ticket.Create().SetTicketID("history").SetCreatorUserID("creator").SetSubject("test").SaveX(t.Context())
	visible := db.TicketMessage.Create().SetTicketID(row.ID).SetSenderUserID("creator").SetMessage("ticket contents").SaveX(t.Context())
	db.TicketMessage.Create().SetTicketID(row.ID).SetSenderRole(ticketmessage.SenderRoleSystem).SetInternal(true).
		SetMessage(ticketsModule.AssignmentEventPrefix + "super -> Unassigned").ExecX(t.Context())
	for _, tc := range []struct {
		actor, role string
		messages    int
	}{
		{"admin", adminCoreModule.RoleAdmin, 1}, {"super", adminCoreModule.RoleSuperAdmin, 2},
	} {
		app := newAdminTicketVisibilityTestApp(tc.actor, tc.role)
		app.Get("/tickets/:ticket_id", handleAdminGetTicketDetail(helper))
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/tickets/history", nil))
		if err != nil {
			t.Fatal(err)
		}
		var body struct {
			UpdatedData adminTicketDetailResponse `json:"updatedData"`
		}
		err = json.UnmarshalRead(resp.Body, &body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || len(body.UpdatedData.Messages) != tc.messages || body.UpdatedData.Messages[0].ID != visible.ID {
			t.Fatalf("unexpected %s ticket detail: status %d, messages %d, err %v", tc.role, resp.StatusCode, len(body.UpdatedData.Messages), err)
		}
	}
}

func TestAdminTicketViewsHideAssignmentParticipantsAfterPromotion(t *testing.T) {
	helper := newAdminTicketVisibilityTestHelper(t)
	const promotedID = "future-admin"
	const promotedName = "Protected account display name"
	seedAdminTicketVisibilityUser(t, helper, promotedID, adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, helper, "support", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, helper, "supervisor", adminCoreModule.RoleSuperAdmin)
	seedAdminTicketVisibilityUser(t, helper, "creator", adminCoreModule.RoleUser)
	db := helper.DBManager.DB
	db.User.UpdateOneID(promotedID).SetName(promotedName).ExecX(t.Context())
	row := db.Ticket.Create().SetTicketID("history").SetCreatorUserID("creator").SetSubject("test").SaveX(t.Context())
	db.TicketMessage.Create().SetTicketID(row.ID).SetSenderUserID("creator").SetMessage("ticket contents").ExecX(t.Context())

	testApp := func(actor, role string) *fiber.App {
		app := newAdminTicketVisibilityTestApp(actor, role)
		app.Get("/tickets", handleAdminListTickets(helper))
		app.Get("/tickets/:ticket_id", handleAdminGetTicketDetail(helper))
		app.Put("/tickets/:ticket_id/assign", handleAdminAssignTicket(helper))
		return app
	}
	futureAdmin := testApp(promotedID, adminCoreModule.RoleAdmin)
	ordinary := testApp("support", adminCoreModule.RoleAdmin)
	supervisor := testApp("supervisor", adminCoreModule.RoleSuperAdmin)
	const assignURL = "/tickets/history/assign"
	const assignToFutureAdmin = `{"assigneeAdminId":"future-admin"}`
	const unassign = `{"assigneeAdminId":null}`
	requestAdminTicketView(t, futureAdmin, http.MethodPut, assignURL, assignToFutureAdmin, http.StatusOK)
	// This event references the promoted user but is attributed to another
	// ordinary administrator. Filtering by the sender alone misses it.
	requestAdminTicketView(t, ordinary, http.MethodPut, assignURL, unassign, http.StatusOK)
	requestAdminTicketView(t, futureAdmin, http.MethodPut, assignURL, assignToFutureAdmin, http.StatusOK)
	db.User.UpdateOneID(promotedID).SetRole(userSchema.RoleSuperAdmin).ExecX(t.Context())
	requestAdminTicketView(t, ordinary, http.MethodGet, "/tickets/history", "", http.StatusNotFound)
	requestAdminTicketView(t, supervisor, http.MethodPut, assignURL, `{"assigneeAdminId":"support"}`, http.StatusOK)
	requestAdminTicketView(t, supervisor, http.MethodPut, assignURL, unassign, http.StatusOK)

	for _, path := range []string{"/tickets/history", "/tickets"} {
		body := string(requestAdminTicketView(t, ordinary, http.MethodGet, path, "", http.StatusOK))
		if strings.Contains(body, promotedID) || strings.Contains(body, promotedName) || !strings.Contains(body, "ticket contents") {
			t.Fatalf("%s exposed a historical assignee or hid the visible ticket", path)
		}
	}
	var history struct {
		UpdatedData adminTicketDetailResponse `json:"updatedData"`
	}
	raw := requestAdminTicketView(t, supervisor, http.MethodGet, "/tickets/history", "", http.StatusOK)
	if err := json.Unmarshal(raw, &history); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("%s%s (%s) -> Unassigned", ticketsModule.AssignmentEventPrefix, promotedName, promotedID)
	for _, message := range history.UpdatedData.Messages {
		if message.SenderUserID == "support" && message.Message == want {
			return
		}
	}
	t.Fatal("super admin lost the historical assignment record")
}

func TestAdminTicketOlderPageKeepsLatestVisibleSummary(t *testing.T) {
	helper := newAdminTicketVisibilityTestHelper(t)
	seedAdminTicketVisibilityUser(t, helper, "support", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, helper, "supervisor", adminCoreModule.RoleSuperAdmin)
	seedAdminTicketVisibilityUser(t, helper, "creator", adminCoreModule.RoleUser)
	db := helper.DBManager.DB
	row := db.Ticket.Create().SetTicketID("thread").SetCreatorUserID("creator").SetSubject("test").SaveX(t.Context())
	stamp := time.Now().UTC().Truncate(time.Second)
	messages := make([]*postgresql.TicketMessageCreate, 0, 101)
	for i := range 101 {
		messages = append(messages, db.TicketMessage.Create().SetTicketID(row.ID).
			SetSenderUserID("creator").SetMessage(fmt.Sprintf("message %d", i)).
			SetCreatedAt(stamp.Add(time.Duration(i)*time.Second)))
	}
	stored := db.TicketMessage.CreateBulk(messages...).SaveX(t.Context())
	db.TicketMessage.Create().SetTicketID(row.ID).SetSenderUserID("supervisor").
		SetSenderRole(ticketmessage.SenderRoleAdmin).SetInternal(true).SetMessage("hidden note").
		SetCreatedAt(stamp.Add(101 * time.Second)).ExecX(t.Context())
	app := newAdminTicketVisibilityTestApp("support", adminCoreModule.RoleAdmin)
	app.Get("/tickets/:ticket_id", handleAdminGetTicketDetail(helper))
	read := func(query string, wantCursor bool) adminTicketDetailResponse {
		t.Helper()
		raw := requestAdminTicketView(t, app, http.MethodGet, "/tickets/thread"+query, "", http.StatusOK)
		if strings.Contains(string(raw), `"nextBeforeMessageId":`) != wantCursor {
			t.Fatalf("unexpected continuation field on page %q", query)
		}
		var body struct {
			UpdatedData adminTicketDetailResponse `json:"updatedData"`
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Fatal(err)
		}
		item := body.UpdatedData.Ticket
		latest := stored[len(stored)-1]
		if item.LastMessagePreview != latest.Message || item.LastMessageAt == nil || !item.LastMessageAt.Equal(latest.CreatedAt) ||
			item.LastMessageSenderRole != string(latest.SenderRole) || item.LastMessageInternal == nil || *item.LastMessageInternal {
			t.Fatalf("page %q changed the latest visible message summary", query)
		}
		return body.UpdatedData
	}
	first := read("", true)
	if first.NextBeforeMessageID != stored[1].ID || len(first.Messages) != 100 {
		t.Fatal("unexpected first page")
	}
	older := read(fmt.Sprintf("?before_message_id=%d", first.NextBeforeMessageID), false)
	if len(older.Messages) != 1 || older.Messages[0].ID != stored[0].ID {
		t.Fatal("older page did not retain its own messages")
	}
}

// A ticket outlives the account it came from. Who sees it in the list also opens,
// answers and closes it.
func TestAdminsWorkOnTicketsOfDeletedUsers(t *testing.T) {
	for _, role := range []string{adminCoreModule.RoleAdmin, adminCoreModule.RoleSuperAdmin} {
		t.Run(role, func(t *testing.T) {
			helper := newAdminTicketVisibilityTestHelper(t)
			db := helper.DBManager.DB
			seedAdminTicketVisibilityUser(t, helper, "actor", role)
			seedAdminTicketVisibilityUser(t, helper, "deleted", adminCoreModule.RoleUser)
			seedAdminTicketVisibilityUser(t, helper, "super", adminCoreModule.RoleSuperAdmin)
			seedAdminTicketVisibilityTicket(t, helper, "open", "deleted", time.Now().UTC())
			seedAdminTicketVisibilityTicket(t, helper, "of-super-admin", "deleted", time.Now().UTC())
			db.Ticket.Update().Where(ticket.TicketIDEQ("of-super-admin")).SetAssigneeAdminID("super").ExecX(t.Context())
			db.User.DeleteOneID("deleted").ExecX(t.Context())

			app := newAdminTicketVisibilityTestApp("actor", role)
			app.Get("/tickets", handleAdminListTickets(helper))
			app.Get("/tickets/:ticket_id", handleAdminGetTicketDetail(helper))
			app.Post("/tickets/:ticket_id/messages", handleAdminAppendTicketMessage(helper, ticketsModule.NotificationConfig{}))
			app.Put("/tickets/:ticket_id/status", handleAdminUpdateTicketStatus(helper))
			app.Put("/tickets/:ticket_id/assign", handleAdminAssignTicket(helper))

			listed := string(requestAdminTicketView(t, app, http.MethodGet, "/tickets", "", http.StatusOK))
			for id, visible := range map[string]bool{"open": true, "of-super-admin": role == adminCoreModule.RoleSuperAdmin} {
				if strings.Contains(listed, `"ticketId":"`+id+`"`) != visible {
					t.Fatalf("%s in the list = %v, want %v: %s", id, !visible, visible, listed)
				}
				want := http.StatusNotFound
				if visible {
					want = http.StatusOK
				}
				requestAdminTicketView(t, app, http.MethodGet, "/tickets/"+id, "", want)
				requestAdminTicketView(t, app, http.MethodPost, "/tickets/"+id+"/messages", `{"message":"an answer"}`, want)
				requestAdminTicketView(t, app, http.MethodPut, "/tickets/"+id+"/assign", `{"assigneeAdminId":"actor"}`, want)
				requestAdminTicketView(t, app, http.MethodPut, "/tickets/"+id+"/status", `{"status":"closed"}`, want)
			}
			if row := db.Ticket.Query().Where(ticket.TicketIDEQ("open")).OnlyX(t.Context()); row.Status != ticket.StatusClosed {
				t.Errorf("status = %s", row.Status)
			}
		})
	}
}

func requestAdminTicketView(t *testing.T, app *fiber.App, method, path, body string, want int) []byte {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != want {
		t.Fatalf("%s %s: status %d, want %d, err %v", method, path, resp.StatusCode, want, err)
	}
	return raw
}

func TestTicketDetailTellsWhatASupportAgentWrote(t *testing.T) {
	helper := newAdminTicketVisibilityTestHelper(t)
	seedAdminTicketVisibilityUser(t, helper, "admin", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, helper, "creator", adminCoreModule.RoleUser)
	seedAdminTicketVisibilityTicket(t, helper, "visible", "creator", time.Now().UTC())
	row := helper.DBManager.DB.Ticket.Query().OnlyX(t.Context())
	helper.DBManager.DB.TicketMessage.Create().SetTicketID(row.ID).SetSenderRole(ticketmessage.SenderRoleAdmin).SetSenderUserID("admin").
		SetMessage("by the agent").SetViaAgent(true).ExecX(t.Context())
	app := newAdminTicketVisibilityTestApp("admin", adminCoreModule.RoleAdmin)
	app.Get("/tickets/:ticket_id", handleAdminGetTicketDetail(helper))
	app.Post("/tickets/:ticket_id/messages", handleAdminAppendTicketMessage(helper, ticketsModule.NotificationConfig{}))
	if answer := requestAdminTicketView(t, app, http.MethodPost, "/tickets/visible/messages", `{"message":"by hand"}`, http.StatusOK); !strings.Contains(string(answer), `"viaAgent":false`) {
		t.Errorf("a reply by hand answers %s", answer)
	}
	var body struct {
		UpdatedData adminTicketDetailResponse `json:"updatedData"`
	}
	if err := json.Unmarshal(requestAdminTicketView(t, app, http.MethodGet, "/tickets/visible", "", http.StatusOK), &body); err != nil {
		t.Fatal(err)
	}
	if got := body.UpdatedData.Messages; len(got) != 2 || !got[0].ViaAgent || got[0].SenderUserID != "admin" || got[1].ViaAgent {
		t.Fatalf("messages = %+v", got)
	}
}

func TestOrdinaryAdminCanReplyAndResolveVisibleTicket(t *testing.T) {
	helper := newAdminTicketVisibilityTestHelper(t)
	seedAdminTicketVisibilityUser(t, helper, "admin", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, helper, "creator", adminCoreModule.RoleUser)
	seedAdminTicketVisibilityTicket(t, helper, "visible", "creator", time.Now().UTC())
	app := newAdminTicketVisibilityTestApp("admin", adminCoreModule.RoleAdmin)
	app.Post("/tickets/:ticket_id/messages", handleAdminAppendTicketMessage(helper, ticketsModule.NotificationConfig{}))
	app.Put("/tickets/:ticket_id/status", handleAdminUpdateTicketStatus(helper))
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodPost, "/tickets/visible/messages", `{"message":"support reply"}`},
		{http.MethodPut, "/tickets/visible/status", `{"status":"resolved"}`},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s returned %d", tc.method, tc.path, resp.StatusCode)
		}
	}
	row := helper.DBManager.DB.Ticket.Query().Where(ticket.TicketIDEQ("visible")).OnlyX(t.Context())
	if row.Status != ticket.StatusResolved || row.QueryMessages().CountX(t.Context()) != 2 {
		t.Fatal("ordinary support could not update and reply to a visible ticket")
	}
}

// An error that can be tried again, and no reply that nobody is told of.
func TestAdminReplyNeedsAPlaceInTheMailQueue(t *testing.T) {
	helper := newAdminTicketVisibilityTestHelper(t)
	helper.SMTPClient = new(harukiSMTP.HarukiSMTPClient)
	seedAdminTicketVisibilityUser(t, helper, "admin", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, helper, "creator", adminCoreModule.RoleUser)
	seedAdminTicketVisibilityTicket(t, helper, "open", "creator", time.Now().UTC())
	app := newAdminTicketVisibilityTestApp("admin", adminCoreModule.RoleAdmin)
	app.Post("/tickets/:ticket_id/messages", handleAdminAppendTicketMessage(helper, ticketsModule.NotificationConfig{}))
	for place := mailnotify.ReserveTicket(); place != nil; place = mailnotify.ReserveTicket() {
		defer place.Cancel()
	}
	requestAdminTicketView(t, app, http.MethodPost, "/tickets/open/messages", `{"message":"an answer"}`, http.StatusServiceUnavailable)
	if n := helper.DBManager.DB.TicketMessage.Query().CountX(t.Context()); n != 0 {
		t.Fatalf("%d replies without a mail", n)
	}
	requestAdminTicketView(t, app, http.MethodPost, "/tickets/open/messages", `{"message":"a note","internal":true}`, http.StatusOK)
}

func TestAdminReplyLimitCountsCharacters(t *testing.T) {
	helper := newAdminTicketVisibilityTestHelper(t)
	seedAdminTicketVisibilityUser(t, helper, "admin", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, helper, "creator", adminCoreModule.RoleUser)
	seedAdminTicketVisibilityTicket(t, helper, "open", "creator", time.Now().UTC())
	app := newAdminTicketVisibilityTestApp("admin", adminCoreModule.RoleAdmin)
	app.Post("/tickets/:ticket_id/messages", handleAdminAppendTicketMessage(helper, ticketsModule.NotificationConfig{}))

	message := strings.Repeat("文", ticketsModule.MaxMessageRunes)
	requestAdminTicketView(t, app, http.MethodPost, "/tickets/open/messages", `{"message":"`+message+`文"}`, http.StatusBadRequest)
	requestAdminTicketView(t, app, http.MethodPost, "/tickets/open/messages", `{"message":"`+message+`"}`, http.StatusOK)
	if got := helper.DBManager.DB.TicketMessage.Query().OnlyX(t.Context()).Message; got != message {
		t.Fatal("admin reply was not stored unchanged")
	}
}

func TestHandleAdminAssignTicketEnforcesAssigneeRoleBoundary(t *testing.T) {
	apiHelper := newAdminTicketVisibilityTestHelper(t)
	seedAdminTicketVisibilityUser(t, apiHelper, "admin-actor", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, apiHelper, "user-creator", adminCoreModule.RoleUser)
	seedAdminTicketVisibilityUser(t, apiHelper, "super-target", adminCoreModule.RoleSuperAdmin)
	seedAdminTicketVisibilityTicket(t, apiHelper, "ticket-user", "user-creator", time.Now().UTC())

	app := newAdminTicketVisibilityTestApp("admin-actor", adminCoreModule.RoleAdmin)
	app.Put("/tickets/:ticket_id/assign", handleAdminAssignTicket(apiHelper))

	req := httptest.NewRequest(http.MethodPut, "/tickets/ticket-user/assign", strings.NewReader(`{"assigneeAdminId":"super-target"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != fiber.StatusForbidden {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusForbidden)
	}

	row, err := apiHelper.DBManager.DB.Ticket.Query().
		Where(ticket.TicketIDEQ("ticket-user")).
		Only(t.Context())
	if err != nil {
		t.Fatalf("query ticket: %v", err)
	}
	if row.AssigneeAdminID != nil {
		t.Fatalf("assignee = %q, want nil", *row.AssigneeAdminID)
	}
}

func TestHandleAdminAssignTicketKeepsSelfAssignmentAvailable(t *testing.T) {
	apiHelper := newAdminTicketVisibilityTestHelper(t)
	seedAdminTicketVisibilityUser(t, apiHelper, "admin-actor", adminCoreModule.RoleAdmin)
	seedAdminTicketVisibilityUser(t, apiHelper, "user-creator", adminCoreModule.RoleUser)
	seedAdminTicketVisibilityTicket(t, apiHelper, "ticket-user", "user-creator", time.Now().UTC())

	app := newAdminTicketVisibilityTestApp("admin-actor", adminCoreModule.RoleAdmin)
	app.Put("/tickets/:ticket_id/assign", handleAdminAssignTicket(apiHelper))

	req := httptest.NewRequest(http.MethodPut, "/tickets/ticket-user/assign", strings.NewReader(`{"assigneeAdminId":"admin-actor"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != fiber.StatusOK {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusOK)
	}

	row, err := apiHelper.DBManager.DB.Ticket.Query().
		Where(ticket.TicketIDEQ("ticket-user")).
		Only(t.Context())
	if err != nil {
		t.Fatalf("query ticket: %v", err)
	}
	if row.AssigneeAdminID == nil || *row.AssigneeAdminID != "admin-actor" {
		t.Fatalf("assignee = %#v, want admin-actor", row.AssigneeAdminID)
	}
}
