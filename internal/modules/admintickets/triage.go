package admintickets

import (
	"context"
	"errors"
	"strings"
	"time"

	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	ticketsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/tickets"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformPagination "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/pagination"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/predicate"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/tickettriage"

	sql "entgo.io/ent/dialect/sql"
	"github.com/gofiber/fiber/v3"
)

const (
	adminAuditActionTicketTriageVerdict = "admin.ticket.triage.verdict"
	maxAdminTicketTriagePageSize        = 100
	triageVerdictNone                   = "none"
)

// adminTicketTriageItem is what the first look at a ticket found. Summary is
// written by a language model that has read the text of somebody unknown: it is
// plain text and may be wrong.
type adminTicketTriageItem struct {
	// State is pending, done, or failed for the reason in errorCode.
	State string `json:"state"`
	Mode  string `json:"mode"`
	Topic string `json:"topic"`
	// SuggestedAction is human, answer, ask or close; null while pending.
	SuggestedAction *string    `json:"suggestedAction"`
	MissingDetails  []string   `json:"missingDetails"`
	Summary         string     `json:"summary"`
	Language        string     `json:"language"`
	DuplicateOf     *string    `json:"duplicateOf"`
	ErrorCode       string     `json:"errorCode"`
	Model           string     `json:"model"`
	PromptVersion   string     `json:"promptVersion"`
	CreatedAt       time.Time  `json:"createdAt"`
	DecidedAt       *time.Time `json:"decidedAt"`
	// Verdict is what an administrator thinks of it: right, wrong or null.
	Verdict         *string    `json:"verdict"`
	VerdictByUserID *string    `json:"verdictByUserId"`
	VerdictAt       *time.Time `json:"verdictAt"`
}

type adminTriagedTicket struct {
	TicketID string `json:"ticketId"`
	Subject  string `json:"subject"`
	// Message is the first one, which is what the model was asked about.
	Message   string    `json:"message"`
	Category  string    `json:"category"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"createdAt"`
}

type adminTriagedTicketItem struct {
	Ticket adminTriagedTicket    `json:"ticket"`
	Triage adminTicketTriageItem `json:"triage"`
}

// adminTicketTriageCounts is over all tickets that the administrator may see,
// whatever the filter.
type adminTicketTriageCounts struct {
	Pending    int `json:"pending"`
	Failed     int `json:"failed"`
	Unreviewed int `json:"unreviewed"`
	Right      int `json:"right"`
	Wrong      int `json:"wrong"`
}

type adminTicketTriageListResponse struct {
	Page       int                      `json:"page"`
	PageSize   int                      `json:"pageSize"`
	Total      int                      `json:"total"`
	TotalPages int                      `json:"totalPages"`
	HasMore    bool                     `json:"hasMore"`
	Counts     adminTicketTriageCounts  `json:"counts"`
	Items      []adminTriagedTicketItem `json:"items"`
}

// RegisterAdminTicketTriageRoutes registers what administrators see of the first
// look at new tickets, and where they say whether it was right. Call it only when
// that is switched on: its table need not exist otherwise.
func RegisterAdminTicketTriageRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, adminGroup fiber.Router) {
	requireAdmin := adminCoreModule.RequireAdmin(apiHelper)
	adminGroup.Get("/ticket-triage", requireAdmin, handleAdminListTicketTriage(apiHelper))
	adminGroup.Get("/tickets/:ticket_id/triage", requireAdmin, handleAdminGetTicketTriage(apiHelper))
	adminGroup.Put("/tickets/:ticket_id/triage/verdict", requireAdmin, handleAdminSetTicketTriageVerdict(apiHelper))
}

func utcOrNil(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	utc := t.UTC()
	return &utc
}

func stringOrNil[T ~string](value *T) *string {
	if value == nil {
		return nil
	}
	return new(string(*value))
}

func buildAdminTicketTriageItem(row *postgresql.TicketTriage) adminTicketTriageItem {
	item := adminTicketTriageItem{
		State:           string(row.State),
		Mode:            string(row.Mode),
		Topic:           row.Topic,
		SuggestedAction: stringOrNil(row.SuggestedAction),
		MissingDetails:  row.MissingDetails,
		Summary:         row.Summary,
		Language:        row.Language,
		DuplicateOf:     row.DuplicateOf,
		ErrorCode:       row.ErrorCode,
		Model:           row.Model,
		PromptVersion:   row.PromptVersion,
		CreatedAt:       row.CreatedAt.UTC(),
		DecidedAt:       utcOrNil(row.DecidedAt),
		Verdict:         stringOrNil(row.Verdict),
		VerdictByUserID: row.VerdictByUserID,
		VerdictAt:       utcOrNil(row.VerdictAt),
	}
	if item.MissingDetails == nil {
		item.MissingDetails = []string{}
	}
	return item
}

func parseTriageFilters(c fiber.Ctx) (where []predicate.TicketTriage, page, pageSize int, err error) {
	page, pageSize, err = platformPagination.ParsePageAndPageSize(c, defaultAdminTicketPage, defaultAdminTicketPageSize, maxAdminTicketTriagePageSize)
	if err != nil {
		return nil, 0, 0, err
	}
	if raw := strings.TrimSpace(c.Query("verdict")); raw == triageVerdictNone {
		// What is left to look at; there is nothing to say about the others.
		where = append(where, tickettriage.StateEQ(tickettriage.StateDone), tickettriage.VerdictIsNil())
	} else if raw != "" {
		verdict := tickettriage.Verdict(strings.Clone(raw))
		if tickettriage.VerdictValidator(verdict) != nil {
			return nil, 0, 0, fiber.NewError(fiber.StatusBadRequest, "verdict must be none, right or wrong")
		}
		where = append(where, tickettriage.VerdictEQ(verdict))
	}
	if raw := strings.TrimSpace(c.Query("state")); raw != "" {
		state := tickettriage.State(strings.Clone(raw))
		if tickettriage.StateValidator(state) != nil {
			return nil, 0, 0, fiber.NewError(fiber.StatusBadRequest, "state must be pending, done or failed")
		}
		where = append(where, tickettriage.StateEQ(state))
	}
	if raw := strings.TrimSpace(c.Query("action")); raw != "" {
		action := tickettriage.SuggestedAction(strings.Clone(raw))
		if tickettriage.SuggestedActionValidator(action) != nil {
			return nil, 0, 0, fiber.NewError(fiber.StatusBadRequest, "action must be human, answer, ask or close")
		}
		where = append(where, tickettriage.SuggestedActionEQ(action))
	}
	return where, page, pageSize, nil
}

// loadFirstMessages returns what the creators of these tickets wrote first, by
// the ID of the ticket.
func loadFirstMessages(ctx context.Context, db *postgresql.Client, rows []*postgresql.TicketTriage) (map[int]string, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	ticketIDs := make([]any, len(rows))
	for i, row := range rows {
		ticketIDs[i] = row.TicketID
	}
	messages, err := db.TicketMessage.Query().Where(func(s *sql.Selector) {
		written := sql.Dialect(s.Dialect()).Table(ticketmessage.Table).As("written")
		s.Where(sql.In(s.C(ticketmessage.FieldID), sql.Dialect(s.Dialect()).
			Select(sql.Min(written.C(ticketmessage.FieldID))).From(written).
			Where(sql.And(
				sql.In(written.C(ticketmessage.FieldTicketID), ticketIDs...),
				sql.EQ(written.C(ticketmessage.FieldSenderRole), ticketmessage.SenderRoleUser),
			)).
			GroupBy(written.C(ticketmessage.FieldTicketID))))
	}).All(ctx)
	if err != nil {
		return nil, err
	}
	first := make(map[int]string, len(messages))
	for _, message := range messages {
		first[message.TicketID] = message.Message
	}
	return first, nil
}

func countTicketTriage(ctx context.Context, query *postgresql.TicketTriageQuery) (adminTicketTriageCounts, error) {
	var groups []struct {
		State   string  `json:"state"`
		Verdict *string `json:"verdict"`
		Count   int     `json:"count"`
	}
	var counts adminTicketTriageCounts
	err := query.GroupBy(tickettriage.FieldState, tickettriage.FieldVerdict).Aggregate(postgresql.Count()).Scan(ctx, &groups)
	for _, group := range groups {
		switch {
		case group.State == string(tickettriage.StatePending):
			counts.Pending += group.Count
		case group.State == string(tickettriage.StateFailed):
			counts.Failed += group.Count
		case group.Verdict == nil:
			counts.Unreviewed += group.Count
		case *group.Verdict == string(tickettriage.VerdictRight):
			counts.Right += group.Count
		default:
			counts.Wrong += group.Count
		}
	}
	return counts, err
}

func handleAdminListTicketTriage(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		_, actorRole, err := adminCoreModule.CurrentAdminActor(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrUnauthorized(c, err, "missing user session")
		}
		where, page, pageSize, err := parseTriageFilters(c)
		if err != nil {
			return adminCoreModule.RespondFiberOrBadRequest(c, err, "invalid filters")
		}

		visible := apiHelper.DBManager.DB.TicketTriage.Query().
			Where(tickettriage.HasTicketWith(ticketsModule.LimitAdminTicketVisibility(actorRole)))
		counts, err := countTicketTriage(c.Context(), visible.Clone())
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to count judged tickets")
		}
		query := visible.Where(where...)
		total, err := query.Clone().Count(c.Context())
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to count judged tickets")
		}
		rows, err := query.WithTicket().
			Order(tickettriage.ByID(sql.OrderDesc())).
			Offset((page - 1) * pageSize).Limit(pageSize).
			All(c.Context())
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query judged tickets")
		}
		messages, err := loadFirstMessages(c.Context(), apiHelper.DBManager.DB, rows)
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to query the messages of judged tickets")
		}
		totalPages := platformPagination.CalculateTotalPages(total, pageSize)
		resp := adminTicketTriageListResponse{
			Page: page, PageSize: pageSize, Total: total, TotalPages: totalPages,
			HasMore: platformPagination.HasMoreByTotalPages(page, totalPages),
			Counts:  counts,
			Items:   make([]adminTriagedTicketItem, 0, len(rows)),
		}
		for _, row := range rows {
			of := row.Edges.Ticket
			if of == nil {
				continue // deleted since
			}
			item := adminTriagedTicketItem{
				Ticket: adminTriagedTicket{TicketID: of.TicketID, Subject: of.Subject, Message: messages[of.ID], Status: string(of.Status), CreatedAt: of.CreatedAt.UTC()},
				Triage: buildAdminTicketTriageItem(row),
			}
			if of.Category != nil {
				item.Ticket.Category = *of.Category
			}
			resp.Items = append(resp.Items, item)
		}
		return harukiAPIHelper.Responses.SuccessResponse(c, "success", &resp)
	}
}

// findTicketTriage is the judgement of the ticket that the request names, or what
// to answer instead.
func findTicketTriage(c fiber.Ctx, apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) (row *postgresql.TicketTriage, ticketID, actorUserID string, refusal *fiber.Error) {
	actorUserID, actorRole, err := adminCoreModule.CurrentAdminActor(c)
	if err != nil {
		if errors.As(err, &refusal) {
			return nil, "", "", refusal
		}
		return nil, "", "", fiber.NewError(fiber.StatusUnauthorized, "missing user session")
	}
	of, err := queryAdminTicketByPublicID(c, apiHelper, strings.TrimSpace(c.Params("ticket_id")), actorRole)
	if postgresql.IsNotFound(err) {
		return nil, "", "", fiber.NewError(fiber.StatusNotFound, "ticket not found")
	}
	if err != nil {
		return nil, "", "", harukiAPIHelper.InternalError(c, err, "failed to query ticket")
	}
	if err := ensureAdminCanManageTicketCreator(c, apiHelper, actorUserID, actorRole, of); err != nil {
		if errors.As(err, &refusal) {
			return nil, "", "", refusal
		}
		return nil, "", "", harukiAPIHelper.InternalError(c, err, "failed to authorize ticket")
	}
	row, err = apiHelper.DBManager.DB.TicketTriage.Query().Where(tickettriage.TicketIDEQ(of.ID)).Only(c.Context())
	if postgresql.IsNotFound(err) {
		return nil, "", "", fiber.NewError(fiber.StatusNotFound, "ticket was not judged")
	}
	if err != nil {
		return nil, "", "", harukiAPIHelper.InternalError(c, err, "failed to query the judgement of a ticket")
	}
	return row, of.TicketID, actorUserID, nil
}

func handleAdminGetTicketTriage(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		row, _, _, refusal := findTicketTriage(c, apiHelper)
		if refusal != nil {
			return harukiAPIHelper.RespondError(c, refusal)
		}
		item := buildAdminTicketTriageItem(row)
		return harukiAPIHelper.Responses.SuccessResponse(c, "success", &item)
	}
}

func handleAdminSetTicketTriageVerdict(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) fiber.Handler {
	return func(c fiber.Ctx) error {
		var payload struct {
			// Verdict is right, wrong, or null to take it back.
			Verdict *string `json:"verdict"`
		}
		if err := c.Bind().Body(&payload); err != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "invalid request payload")
		}
		if payload.Verdict != nil && tickettriage.VerdictValidator(tickettriage.Verdict(*payload.Verdict)) != nil {
			return harukiAPIHelper.ErrorBadRequest(c, "verdict must be right, wrong or null")
		}
		row, ticketID, actorUserID, refusal := findTicketTriage(c, apiHelper)
		if refusal != nil {
			return harukiAPIHelper.RespondError(c, refusal)
		}
		// There is nothing to judge about a ticket that the model did not judge.
		update := apiHelper.DBManager.DB.TicketTriage.UpdateOneID(row.ID).Where(tickettriage.StateEQ(tickettriage.StateDone))
		verdict := triageVerdictNone
		if payload.Verdict == nil {
			update.ClearVerdict().ClearVerdictByUserID().ClearVerdictAt()
		} else {
			verdict = *payload.Verdict
			update.SetVerdict(tickettriage.Verdict(verdict)).SetVerdictByUserID(actorUserID).SetVerdictAt(adminNowUTC())
		}
		row, err := update.Save(c.Context())
		if postgresql.IsNotFound(err) {
			return harukiAPIHelper.Responses.UpdatedDataResponse[string](c, fiber.StatusConflict, "ticket was not judged", nil)
		}
		if err != nil {
			return harukiAPIHelper.ErrorInternal(c, err, "failed to save the verdict")
		}
		adminCoreModule.WriteAdminAuditLog(c, apiHelper, adminAuditActionTicketTriageVerdict, adminAuditTargetTypeTicket, ticketID, harukiAPIHelper.SystemLogResultSuccess, map[string]any{"verdict": verdict})
		item := buildAdminTicketTriageItem(row)
		return harukiAPIHelper.Responses.SuccessResponse(c, "verdict saved", &item)
	}
}
