package admintickets

import (
	"net/http"
	"strings"
	"testing"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/tickettriage"

	json "encoding/json/v2"

	"github.com/gofiber/fiber/v3"
)

// seedTriagedTickets makes one ticket for each kind of judgement, the last one by
// a super administrator, and one that was never judged.
func seedTriagedTickets(t *testing.T, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) {
	t.Helper()
	for id, role := range map[string]string{"admin-actor": adminCoreModule.RoleAdmin, "super-actor": adminCoreModule.RoleSuperAdmin, "user-creator": adminCoreModule.RoleUser} {
		seedAdminTicketVisibilityUser(t, apiHelper, id, role)
	}
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	db := apiHelper.DBManager.DB
	for _, id := range []string{"answer", "close", "pending", "failed", "of-super", "never"} {
		creator := "user-creator"
		if id == "of-super" {
			creator = "super-actor"
		}
		seedAdminTicketVisibilityTicket(t, apiHelper, id, creator, now)
		ticketRow := db.Ticket.Query().Where(ticket.TicketIDEQ(id)).OnlyX(t.Context()).ID
		// The first message of the creator counts, not what came before or after it.
		for _, message := range []struct {
			role ticketmessage.SenderRole
			text string
		}{{ticketmessage.SenderRoleSystem, "event"}, {ticketmessage.SenderRoleUser, "first of " + id}, {ticketmessage.SenderRoleAdmin, "reply"}, {ticketmessage.SenderRoleUser, "second"}} {
			if id != "pending" || message.role != ticketmessage.SenderRoleUser {
				db.TicketMessage.Create().SetTicketID(ticketRow).SetSenderRole(message.role).SetMessage(message.text).ExecX(t.Context())
			}
		}
		if id == "never" {
			continue
		}
		create := db.TicketTriage.Create().SetTicketID(ticketRow).
			SetMode(tickettriage.ModeObserve).SetCreatedAt(now)
		switch id {
		case "pending":
		case "failed":
			create.SetState(tickettriage.StateFailed).SetSuggestedAction(tickettriage.SuggestedActionHuman).SetErrorCode("provider_timeout").SetDecidedAt(now)
		default:
			action := tickettriage.SuggestedActionAnswer
			if id == "close" {
				action = tickettriage.SuggestedActionClose
			}
			create.SetState(tickettriage.StateDone).SetSuggestedAction(action).SetTopic("how_to_upload").SetSummary("摘要").
				SetMissingDetails([]string{"server"}).SetDuplicateOf("earlier").SetModel("m").SetDecidedAt(now)
		}
		create.ExecX(t.Context())
	}
}

func newTriageTestApp(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, actorUserID, actorRole string) *fiber.App {
	app := newAdminTicketVisibilityTestApp(actorUserID, actorRole)
	app.Get("/ticket-triage", handleAdminListTicketTriage(apiHelper))
	app.Get("/tickets/:ticket_id/triage", handleAdminGetTicketTriage(apiHelper))
	app.Put("/tickets/:ticket_id/triage/verdict", handleAdminSetTicketTriageVerdict(apiHelper))
	return app
}

func listTriage(t *testing.T, app *fiber.App, query string) (adminTicketTriageListResponse, string) {
	t.Helper()
	var decoded struct {
		UpdatedData adminTicketTriageListResponse `json:"updatedData"`
	}
	if err := json.Unmarshal(requestAdminTicketView(t, app, http.MethodGet, "/ticket-triage"+query, "", http.StatusOK), &decoded); err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(decoded.UpdatedData.Items))
	for _, item := range decoded.UpdatedData.Items {
		ids = append(ids, item.Ticket.TicketID)
	}
	return decoded.UpdatedData, strings.Join(ids, " ")
}

func TestListTicketTriage(t *testing.T) {
	apiHelper := newAdminTicketVisibilityTestHelper(t)
	seedTriagedTickets(t, apiHelper)
	admin := newTriageTestApp(apiHelper, "admin-actor", adminCoreModule.RoleAdmin)

	// An ordinary administrator sees neither the ticket of a super administrator
	// nor that there is one.
	all, ids := listTriage(t, admin, "")
	if ids != "failed pending close answer" || all.Total != 4 || all.Counts != (adminTicketTriageCounts{Pending: 1, Failed: 1, Unreviewed: 2}) {
		t.Errorf("for an administrator: %s, total %d, %+v", ids, all.Total, all.Counts)
	}
	for _, item := range all.Items {
		want := "first of " + item.Ticket.TicketID
		if item.Ticket.TicketID == "pending" {
			want = "" // the creator wrote nothing
		}
		if item.Ticket.Message != want {
			t.Errorf("message %q of %s", item.Ticket.Message, item.Ticket.TicketID)
		}
	}
	super := newTriageTestApp(apiHelper, "super-actor", adminCoreModule.RoleSuperAdmin)
	if all, ids := listTriage(t, super, ""); ids != "of-super failed pending close answer" || all.Counts.Unreviewed != 3 {
		t.Errorf("for a super administrator: %s, %+v", ids, all.Counts)
	}
	if page, ids := listTriage(t, admin, "?page=2&page_size=3"); ids != "answer" || page.Total != 4 || page.TotalPages != 2 || page.HasMore {
		t.Errorf("second page: %s, %+v", ids, page)
	}

	requestAdminTicketView(t, admin, http.MethodPut, "/tickets/answer/triage/verdict", `{"verdict":"right"}`, http.StatusOK)
	requestAdminTicketView(t, admin, http.MethodPut, "/tickets/close/triage/verdict", `{"verdict":"wrong"}`, http.StatusOK)
	for query, want := range map[string]string{
		"?verdict=none": "", "?verdict=right": "answer", "?verdict=wrong": "close", "?action=close": "close", "?action=human": "failed",
		"?action=answer&verdict=right": "answer", "?action=answer&verdict=wrong": "",
		"?state=failed": "failed", "?state=pending": "pending", "?state=done": "close answer", "?state=failed&verdict=none": "",
	} {
		// The counts are the same whatever the filter.
		if list, ids := listTriage(t, admin, query); ids != want || list.Counts != (adminTicketTriageCounts{Pending: 1, Failed: 1, Right: 1, Wrong: 1}) {
			t.Errorf("%s: %q, want %q; %+v", query, ids, want, list.Counts)
		}
	}
	for _, query := range []string{"?verdict=maybe", "?action=delete", "?state=gone", "?page=0", "?page_size=101"} {
		requestAdminTicketView(t, admin, http.MethodGet, "/ticket-triage"+query, "", http.StatusBadRequest)
	}
}

func TestTicketTriageVerdict(t *testing.T) {
	apiHelper := newAdminTicketVisibilityTestHelper(t)
	seedTriagedTickets(t, apiHelper)
	admin := newTriageTestApp(apiHelper, "admin-actor", adminCoreModule.RoleAdmin)

	decode := func(raw []byte) adminTicketTriageItem {
		t.Helper()
		var decoded struct {
			UpdatedData adminTicketTriageItem `json:"updatedData"`
		}
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded.UpdatedData
	}
	item := decode(requestAdminTicketView(t, admin, http.MethodGet, "/tickets/answer/triage", "", http.StatusOK))
	if item.State != "done" || item.Mode != "observe" || item.SuggestedAction == nil || *item.SuggestedAction != "answer" || item.Summary != "摘要" ||
		len(item.MissingDetails) != 1 || item.DuplicateOf == nil || *item.DuplicateOf != "earlier" || item.DecidedAt == nil || item.Verdict != nil {
		t.Errorf("judgement = %+v", item)
	}
	if item := decode(requestAdminTicketView(t, admin, http.MethodGet, "/tickets/pending/triage", "", http.StatusOK)); item.State != "pending" || item.SuggestedAction != nil || item.MissingDetails == nil {
		t.Errorf("pending = %+v", item)
	}

	item = decode(requestAdminTicketView(t, admin, http.MethodPut, "/tickets/answer/triage/verdict", `{"verdict":"wrong"}`, http.StatusOK))
	if item.Verdict == nil || *item.Verdict != "wrong" || item.VerdictByUserID == nil || *item.VerdictByUserID != "admin-actor" || item.VerdictAt == nil {
		t.Errorf("verdict = %+v", item)
	}
	item = decode(requestAdminTicketView(t, admin, http.MethodPut, "/tickets/answer/triage/verdict", `{"verdict":null}`, http.StatusOK))
	if item.Verdict != nil || item.VerdictByUserID != nil || item.VerdictAt != nil {
		t.Errorf("taken back = %+v", item)
	}
	if entries := apiHelper.DBManager.DB.SystemLog.Query().Where(systemlog.ActionEQ(adminAuditActionTicketTriageVerdict)).AllX(t.Context()); len(entries) != 2 ||
		entries[0].Metadata["verdict"] != "wrong" || entries[1].Metadata["verdict"] != "none" {
		t.Errorf("audit entries %v", entries)
	}

	for _, tc := range []struct {
		path, body string
		want       int
	}{
		{"/tickets/answer/triage/verdict", `{"verdict":"maybe"}`, http.StatusBadRequest},
		{"/tickets/answer/triage/verdict", `{`, http.StatusBadRequest},
		{"/tickets/pending/triage/verdict", `{"verdict":"right"}`, http.StatusConflict},
		{"/tickets/failed/triage/verdict", `{"verdict":"right"}`, http.StatusConflict},
		{"/tickets/never/triage/verdict", `{"verdict":"right"}`, http.StatusNotFound},
		{"/tickets/of-super/triage/verdict", `{"verdict":"right"}`, http.StatusNotFound},
		{"/tickets/unknown/triage/verdict", `{"verdict":"right"}`, http.StatusNotFound},
	} {
		requestAdminTicketView(t, admin, http.MethodPut, tc.path, tc.body, tc.want)
	}
	requestAdminTicketView(t, admin, http.MethodGet, "/tickets/of-super/triage", "", http.StatusNotFound)
	if apiHelper.DBManager.DB.TicketTriage.Query().Where(tickettriage.VerdictNotNil()).CountX(t.Context()) != 0 {
		t.Error("a refused verdict was saved")
	}
}
