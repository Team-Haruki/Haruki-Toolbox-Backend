package usertickets

import (
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/tickets"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"
	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
	goredis "github.com/redis/go-redis/v9"
)

func TestOwnTicketDetailPagesMessagesAndRejectsForeignCursors(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	row := db.Ticket.Create().SetTicketID("owned").SetCreatorUserID("owner").SetSubject("fixture").SaveX(t.Context())
	other := db.Ticket.Create().SetTicketID("other").SetCreatorUserID("other").SetSubject("fixture").SaveX(t.Context())
	stamp := time.Now().UTC().Truncate(time.Second)
	fixtures := make([]*postgresql.TicketMessageCreate, 0, 103)
	for range 102 {
		fixtures = append(fixtures, db.TicketMessage.Create().SetTicketID(row.ID).SetMessage("visible").SetCreatedAt(stamp))
	}
	visible := db.TicketMessage.CreateBulk(fixtures...).SaveX(t.Context())
	internal := db.TicketMessage.Create().SetTicketID(row.ID).SetInternal(true).SetMessage("internal note").SaveX(t.Context())
	foreign := db.TicketMessage.Create().SetTicketID(other.ID).SetMessage("foreign reply").SaveX(t.Context())
	helper := &api.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}}
	app := fiber.New(fiber.Config{JSONEncoder: jsoncodec.Marshal, JSONDecoder: jsoncodec.Unmarshal})
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "owner"); return c.Next() })
	app.Get("/tickets/:ticket_id", handleGetOwnTicketDetail(helper))
	read := func(query string, want int, wantCursor bool) userTicketDetailResponse {
		t.Helper()
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/tickets/owned"+query, nil))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("ticket %s: status=%d want=%d", query, resp.StatusCode, want)
		}
		var body struct {
			UpdatedData userTicketDetailResponse `json:"updatedData"`
		}
		if want == http.StatusOK {
			raw, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), `"nextBeforeMessageId":`) != wantCursor {
				t.Fatalf("ticket %s: unexpected continuation field", query)
			}
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatal(err)
			}
		}
		return body.UpdatedData
	}
	first := read("", http.StatusOK, true)
	if len(first.Messages) != 100 || first.NextBeforeMessageID != visible[2].ID || first.Messages[99].ID != visible[101].ID {
		t.Fatalf("recent page: length=%d cursor=%d", len(first.Messages), first.NextBeforeMessageID)
	}
	second := read(fmt.Sprintf("?before_message_id=%d", first.NextBeforeMessageID), http.StatusOK, false)
	if len(second.Messages) != 2 || second.Messages[0].ID != visible[0].ID || second.Messages[1].ID != visible[1].ID || second.NextBeforeMessageID != 0 {
		t.Fatalf("older page: %#v", second)
	}
	read(fmt.Sprintf("?before_message_id=%d", internal.ID), http.StatusNotFound, false)
	read(fmt.Sprintf("?before_message_id=%d", foreign.ID), http.StatusNotFound, false)
	read("?before_message_id=0", http.StatusBadRequest, false)
}

// That a support agent wrote a reply is for administrators only.
func TestUsersAreNotToldOfTheSupportAgent(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	row := db.Ticket.Create().SetTicketID("owned").SetCreatorUserID("owner").SetSubject("fixture").SaveX(t.Context())
	db.TicketMessage.Create().SetTicketID(row.ID).SetSenderRole(ticketmessage.SenderRoleAdmin).SetViaAgent(true).SetMessage("an answer").ExecX(t.Context())
	helper := &api.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "owner"); return c.Next() })
	app.Get("/tickets", handleListOwnTickets(helper))
	app.Get("/tickets/:ticket_id", handleGetOwnTicketDetail(helper))
	app.Post("/tickets/:ticket_id/messages", handleAppendOwnTicketMessage(helper, tickets.NotificationConfig{}))
	app.Post("/tickets/:ticket_id/close", handleCloseOwnTicket(helper))
	for _, request := range []struct{ method, path, body, shows string }{
		{http.MethodGet, "/tickets", "", "fixture"},
		{http.MethodGet, "/tickets/owned", "", "an answer"},
		{http.MethodPost, "/tickets/owned/messages", `{"message":"thanks"}`, "thanks"},
		{http.MethodPost, "/tickets/owned/close", "", "fixture"},
	} {
		req := httptest.NewRequest(request.method, request.path, strings.NewReader(request.body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), request.shows) {
			t.Fatalf("%s %s: %d %s, %v", request.method, request.path, resp.StatusCode, body, err)
		}
		if strings.Contains(strings.ToLower(string(body)), "agent") {
			t.Errorf("%s %s tells the user: %s", request.method, request.path, body)
		}
	}
}

func TestTicketBodyLimitsAndOwnerList(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	for _, id := range []string{"owner", "other"} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").ExecX(t.Context())
		db.Ticket.Create().SetTicketID(id + "-ticket").SetCreatorUserID(id).SetSubject(id + " fixture").ExecX(t.Context())
	}
	helper := &api.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "owner"); return c.Next() })
	app.Post("/tickets", handleCreateOwnTicket(helper, tickets.NotificationConfig{}))
	app.Get("/tickets", handleListOwnTickets(helper))
	app.Post("/tickets/:ticket_id/messages", handleAppendOwnTicketMessage(helper, tickets.NotificationConfig{}))
	check := func(method, path, body, encoding string, want int) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Content-Encoding", encoding)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s tickets: status %d != %d, err %v", method, resp.StatusCode, want, err)
		}
		return string(data)
	}
	check(http.MethodPost, "/tickets", "{}", "gzip", http.StatusUnsupportedMediaType)
	check(http.MethodPost, "/tickets", strings.Repeat(" ", (64<<10)+1), "identity", http.StatusRequestEntityTooLarge)
	body := `{"subject":"New ticket","message":"Example report","metadata":{"reference":"` + strings.Repeat("a", 16<<10) + `"}}`
	if got := check(http.MethodPost, "/tickets", body, "", http.StatusBadRequest); !strings.Contains(got, "metadata exceeds") {
		t.Fatal("request did not fail at the metadata boundary")
	}
	if got := check(http.MethodGet, "/tickets", "", "", http.StatusOK); !strings.Contains(got, "owner fixture") || strings.Contains(got, "other fixture") {
		t.Fatal("ticket listing did not return only the signed-in user's tickets")
	}
	if got := db.Ticket.Query().CountX(t.Context()); got != 2 {
		t.Fatalf("rejected bodies changed the number of tickets: %d", got)
	}

	helper.SMTPClient = &smtp.HarukiSMTPClient{}
	cache := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: cache.Addr()})
	defer rdb.Close()
	helper.DBManager.Redis = &harukiRedis.HarukiRedisManager{Redis: rdb}
	var reservations []*mailnotify.Reservation
	for reservation := mailnotify.ReserveTicket(); reservation != nil; reservation = mailnotify.ReserveTicket() {
		reservations = append(reservations, reservation)
		defer reservation.Cancel()
	}
	const validTicket = `{"subject":"New ticket","message":"Example report"}`
	const validReply = `{"message":"Example reply"}`
	check(http.MethodPost, "/tickets", validTicket, "", http.StatusServiceUnavailable)
	check(http.MethodPost, "/tickets/owner-ticket/messages", validReply, "", http.StatusServiceUnavailable)
	if got := db.Ticket.Query().CountX(t.Context()); got != 2 {
		t.Fatalf("admission failure saved a ticket: count = %d", got)
	}
	if got := db.TicketMessage.Query().CountX(t.Context()); got != 0 {
		t.Fatalf("admission failure saved a reply: count = %d", got)
	}
	for _, reservation := range reservations {
		reservation.Cancel()
	}
	check(http.MethodPost, "/tickets", validTicket, "", http.StatusOK)
	check(http.MethodPost, "/tickets/owner-ticket/messages", validReply, "", http.StatusOK)
	if got := db.Ticket.Query().CountX(t.Context()); got != 3 {
		t.Fatalf("retry after admission opened saved %d tickets, want 3 total", got)
	}
	if got := db.TicketMessage.Query().CountX(t.Context()); got != 2 {
		t.Fatalf("expected one initial message and one reply, got %d", got)
	}
	key := helper.DBManager.Redis.KeyBuilder().BuildTicketNotificationRateKey("owner")
	if err := rdb.Set(t.Context(), key, ticketNotificationsPerUser-1, ticketNotificationWindow).Err(); err != nil {
		t.Fatal(err)
	}
	check(http.MethodPost, "/tickets/owner-ticket/messages", validReply, "", http.StatusOK)
	check(http.MethodPost, "/tickets", validTicket, "", http.StatusTooManyRequests)
	check(http.MethodPost, "/tickets/owner-ticket/messages", validReply, "", http.StatusTooManyRequests)
	if got := db.TicketMessage.Query().CountX(t.Context()); got != 3 || db.Ticket.Query().CountX(t.Context()) != 3 {
		t.Fatalf("per-user budget failed to protect writes: %d messages", got)
	}
	cache.FastForward(ticketNotificationWindow)
	check(http.MethodPost, "/tickets/owner-ticket/messages", validReply, "", http.StatusOK)
}

func TestTicketTextLimitsCountCharacters(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	helper := &api.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "owner"); return c.Next() })
	app.Post("/tickets", handleCreateOwnTicket(helper, tickets.NotificationConfig{}))
	app.Post("/tickets/:ticket_id/messages", handleAppendOwnTicketMessage(helper, tickets.NotificationConfig{}))
	post := func(path string, payload any, want int) {
		t.Helper()
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(body)))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("POST %s: status %d, want %d", path, resp.StatusCode, want)
		}
	}
	category := strings.Repeat("类", tickets.MaxCategoryRunes)
	subject := strings.Repeat("题", tickets.MaxSubjectRunes)
	message := strings.Repeat("文", tickets.MaxMessageRunes)

	post("/tickets", createUserTicketPayload{Category: category + "类", Subject: subject, Message: message}, http.StatusBadRequest)
	post("/tickets", createUserTicketPayload{Category: category, Subject: subject + "题", Message: message}, http.StatusBadRequest)
	post("/tickets", createUserTicketPayload{Category: category, Subject: subject, Message: message + "文"}, http.StatusBadRequest)
	if got := db.Ticket.Query().CountX(t.Context()); got != 0 {
		t.Fatalf("text above the limit created %d tickets", got)
	}

	post("/tickets", createUserTicketPayload{Category: category, Subject: subject, Message: message}, http.StatusOK)
	row := db.Ticket.Query().OnlyX(t.Context())
	if row.Category == nil || *row.Category != category || row.Subject != subject {
		t.Fatal("ticket category or subject was not stored unchanged")
	}

	post("/tickets/"+row.TicketID+"/messages", appendUserTicketMessagePayload{Message: message + "文"}, http.StatusBadRequest)
	post("/tickets/"+row.TicketID+"/messages", appendUserTicketMessagePayload{Message: message}, http.StatusOK)
	messages := row.QueryMessages().AllX(t.Context())
	if len(messages) != 2 || messages[0].Message != message || messages[1].Message != message {
		t.Fatalf("stored %d messages, want the first message and the reply unchanged", len(messages))
	}
}
