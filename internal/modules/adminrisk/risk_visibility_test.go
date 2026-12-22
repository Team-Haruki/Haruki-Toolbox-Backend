package adminrisk

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/riskevent"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"

	"entgo.io/ent"
	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

func TestOrdinaryRiskResolutionCannotReplaceAConcurrentProtectedResolution(t *testing.T) {
	helper := newAdminRiskTestHelper(t, "admin-risk-concurrent-resolver")
	db := helper.DBManager.DB
	seedAdminRiskUser(t, db, "admin", userSchema.RoleAdmin)
	seedAdminRiskUser(t, db, "super", userSchema.RoleSuperAdmin)
	row := createAdminRiskTestEvent(t, db, time.Now().UTC(), "", "")
	db.RiskEvent.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			if mutation.Op() == ent.OpUpdateOne {
				if err := db.RiskEvent.Update().Where(riskevent.IDEQ(row.ID)).SetResolvedBy("super").SetStatus(riskevent.StatusResolved).Exec(ctx); err != nil {
					return nil, err
				}
			}
			return next.Mutate(ctx, mutation)
		})
	})
	app := newAdminRiskTestApp("admin", "admin")
	app.Post("/events/:event_id/resolve", handleResolveRiskEvent(helper))
	if status := postAdminRiskHandler(t, app, fmt.Sprintf("/events/%d/resolve", row.ID), `{"reason":"ordinary review"}`); status != http.StatusNotFound {
		t.Fatalf("resolution status = %d, want 404", status)
	}
	if saved := db.RiskEvent.GetX(t.Context(), row.ID); saved.ResolvedBy == nil || *saved.ResolvedBy != "super" || saved.Metadata != nil {
		t.Fatal("ordinary admin's resolution changed a newly protected event")
	}
}

func newAdminRiskTestHelper(t *testing.T, databaseName string) *harukiAPIHelper.HarukiToolboxRouterHelpers {
	t.Helper()

	client := enttest.Open(t, "sqlite3", "file:"+databaseName+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = client.Close() })
	return &harukiAPIHelper.HarukiToolboxRouterHelpers{
		DBManager: &database.HarukiToolboxDBManager{DB: client},
	}
}

func seedAdminRiskUser(t *testing.T, db *postgresql.Client, id string, role userSchema.Role) {
	t.Helper()
	if _, err := db.User.Create().
		SetID(id).
		SetName(id).
		SetEmail(id + "@example.com").
		SetRole(role).
		Save(t.Context()); err != nil {
		t.Fatalf("seed user %s: %v", id, err)
	}
}

func newAdminRiskTestApp(actorUserID, actorRole string) *fiber.App {
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", actorUserID)
		c.Locals("userRole", actorRole)
		return c.Next()
	})
	return app
}

func createAdminRiskTestEvent(t *testing.T, db *postgresql.Client, eventTime time.Time, actorUserID, targetUserID string) *postgresql.RiskEvent {
	t.Helper()
	builder := db.RiskEvent.Create().
		SetEventTime(eventTime).
		SetStatus(riskevent.StatusOpen).
		SetSeverity(riskevent.SeverityMedium).
		SetSource("test")
	if actorUserID != "" {
		builder.SetActorUserID(actorUserID)
	}
	if targetUserID != "" {
		builder.SetTargetUserID(targetUserID)
	}
	row, err := builder.Save(t.Context())
	if err != nil {
		t.Fatalf("seed risk event: %v", err)
	}
	return row
}

func getRiskEventsResponse(t *testing.T, app *fiber.App, path string) (int, riskEventQueryResponse) {
	t.Helper()
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, path, nil))
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	var envelope struct {
		UpdatedData riskEventQueryResponse `json:"updatedData"`
	}
	if err := json.UnmarshalRead(resp.Body, &envelope); err != nil {
		t.Fatalf("decode GET %s response: %v", path, err)
	}
	return resp.StatusCode, envelope.UpdatedData
}

func TestHandleListRiskEventsScopesCountAndPaginationByAdminRole(t *testing.T) {
	helper := newAdminRiskTestHelper(t, "admin-risk-visibility")
	db := helper.DBManager.DB
	seedAdminRiskUser(t, db, "admin-1", userSchema.RoleAdmin)
	seedAdminRiskUser(t, db, "user-1", userSchema.RoleUser)
	seedAdminRiskUser(t, db, "super-1", userSchema.RoleSuperAdmin)

	eventTime := time.Now().UTC().Truncate(time.Second)
	visibleFirst := createAdminRiskTestEvent(t, db, eventTime, "", "")
	createAdminRiskTestEvent(t, db, eventTime, "super-1", "user-1")
	visibleSecond := createAdminRiskTestEvent(t, db, eventTime, "user-1", "")
	createAdminRiskTestEvent(t, db, eventTime, "user-1", "super-1")
	visibleThird := createAdminRiskTestEvent(t, db, eventTime, "external-actor", "deleted-target")
	createAdminRiskTestEvent(t, db, eventTime, "user-1", "").Update().
		SetResolvedBy("super-1").SetStatus(riskevent.StatusResolved).SaveX(t.Context())

	query := url.Values{}
	query.Set("from", eventTime.Add(-time.Minute).Format(time.RFC3339))
	query.Set("to", eventTime.Add(time.Minute).Format(time.RFC3339))
	query.Set("sort", riskEventSortIDAsc)
	query.Set("page_size", "2")

	adminApp := newAdminRiskTestApp("admin-1", "admin")
	adminApp.Get("/events", handleListRiskEvents(helper))
	status, firstPage := getRiskEventsResponse(t, adminApp, "/events?"+query.Encode())
	if status != fiber.StatusOK {
		t.Fatalf("admin list status = %d, want %d", status, fiber.StatusOK)
	}
	if firstPage.Total != 3 || firstPage.TotalPages != 2 || !firstPage.HasMore {
		t.Fatalf("admin pagination = total %d, pages %d, hasMore %v; want 3, 2, true", firstPage.Total, firstPage.TotalPages, firstPage.HasMore)
	}
	if len(firstPage.Items) != 2 || firstPage.Items[0].ID != visibleFirst.ID || firstPage.Items[1].ID != visibleSecond.ID {
		t.Fatalf("admin first page IDs = %v, want [%d %d]", riskEventItemIDs(firstPage.Items), visibleFirst.ID, visibleSecond.ID)
	}

	query.Set("page", "2")
	_, secondPage := getRiskEventsResponse(t, adminApp, "/events?"+query.Encode())
	if secondPage.Total != 3 || secondPage.HasMore || len(secondPage.Items) != 1 || secondPage.Items[0].ID != visibleThird.ID {
		t.Fatalf("admin second page = total %d, hasMore %v, IDs %v; want 3, false, [%d]", secondPage.Total, secondPage.HasMore, riskEventItemIDs(secondPage.Items), visibleThird.ID)
	}

	query.Set("page", "1")
	query.Set("page_size", "10")
	superAdminApp := newAdminRiskTestApp("super-1", "super_admin")
	superAdminApp.Get("/events", handleListRiskEvents(helper))
	_, superAdminPage := getRiskEventsResponse(t, superAdminApp, "/events?"+query.Encode())
	if superAdminPage.Total != 6 || len(superAdminPage.Items) != 6 {
		t.Fatalf("super admin list = total %d, items %d; want 6, 6", superAdminPage.Total, len(superAdminPage.Items))
	}
}

func riskEventItemIDs(items []riskEventItem) []int {
	ids := make([]int, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

func postAdminRiskHandler(t *testing.T, app *fiber.App, path, body string) int {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	return resp.StatusCode
}

func TestRiskEventMutationsEnforceReferencedUserRoleBoundary(t *testing.T) {
	helper := newAdminRiskTestHelper(t, "admin-risk-mutations")
	db := helper.DBManager.DB
	seedAdminRiskUser(t, db, "admin-1", userSchema.RoleAdmin)
	seedAdminRiskUser(t, db, "user-1", userSchema.RoleUser)
	seedAdminRiskUser(t, db, "super-1", userSchema.RoleSuperAdmin)

	app := newAdminRiskTestApp("admin-1", "admin")
	app.Post("/events", handleCreateRiskEvent(helper))
	app.Post("/events/:event_id/resolve", handleResolveRiskEvent(helper))

	if status := postAdminRiskHandler(t, app, "/events", `{"actorUserId":"super-1"}`); status != fiber.StatusForbidden {
		t.Fatalf("create with super admin actor status = %d, want %d", status, fiber.StatusForbidden)
	}
	if status := postAdminRiskHandler(t, app, "/events", `{"targetUserId":"super-1"}`); status != fiber.StatusForbidden {
		t.Fatalf("create with super admin target status = %d, want %d", status, fiber.StatusForbidden)
	}
	if status := postAdminRiskHandler(t, app, "/events", `{"actorUserId":"admin-1"}`); status != fiber.StatusOK {
		t.Fatalf("create with current admin actor status = %d, want %d", status, fiber.StatusOK)
	}
	if status := postAdminRiskHandler(t, app, "/events", `{"targetUserId":"admin-1"}`); status != fiber.StatusBadRequest {
		t.Fatalf("create with current admin target status = %d, want %d", status, fiber.StatusBadRequest)
	}
	if status := postAdminRiskHandler(t, app, "/events", `{"targetUserId":"deleted-user"}`); status != fiber.StatusOK {
		t.Fatalf("create with missing historical target status = %d, want %d", status, fiber.StatusOK)
	}

	eventTime := time.Now().UTC()
	hiddenResolve := createAdminRiskTestEvent(t, db, eventTime, "user-1", "super-1")
	if status := postAdminRiskHandler(t, app, fmt.Sprintf("/events/%d/resolve", hiddenResolve.ID), `{}`); status != fiber.StatusNotFound {
		t.Fatalf("resolve event targeting super admin status = %d, want %d", status, fiber.StatusNotFound)
	}
	unchanged, err := db.RiskEvent.Get(t.Context(), hiddenResolve.ID)
	if err != nil {
		t.Fatalf("reload forbidden resolve event: %v", err)
	}
	if unchanged.Status != riskevent.StatusOpen || unchanged.ResolvedAt != nil || unchanged.ResolvedBy != nil {
		t.Fatalf("forbidden resolve mutated event: %#v", unchanged)
	}
	protectedResolution := createAdminRiskTestEvent(t, db, eventTime, "user-1", "").Update().
		SetResolvedBy("super-1").SetResolvedAt(eventTime).SetStatus(riskevent.StatusResolved).SaveX(t.Context())
	if status := postAdminRiskHandler(t, app, fmt.Sprintf("/events/%d/resolve", protectedResolution.ID), `{"reason":"replacement"}`); status != fiber.StatusNotFound {
		t.Fatalf("resolve event with protected resolver = %d", status)
	}
	if row := db.RiskEvent.GetX(t.Context(), protectedResolution.ID); row.ResolvedBy == nil || *row.ResolvedBy != "super-1" || row.Metadata != nil {
		t.Fatal("ordinary admin changed the protected resolution")
	}

	selfActorResolve := createAdminRiskTestEvent(t, db, eventTime, "admin-1", "")
	if status := postAdminRiskHandler(t, app, fmt.Sprintf("/events/%d/resolve", selfActorResolve.ID), `{}`); status != fiber.StatusOK {
		t.Fatalf("resolve event with current admin actor status = %d, want %d", status, fiber.StatusOK)
	}
	selfTargetResolve := createAdminRiskTestEvent(t, db, eventTime, "", "admin-1")
	if status := postAdminRiskHandler(t, app, fmt.Sprintf("/events/%d/resolve", selfTargetResolve.ID), `{}`); status != fiber.StatusBadRequest {
		t.Fatalf("resolve event targeting current admin status = %d, want %d", status, fiber.StatusBadRequest)
	}
}

func requestAdminRiskHandler(t *testing.T, app *fiber.App, method, path string, payload any) (int, string) {
	t.Helper()
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	reply, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(reply)
}

func TestRiskEventTextLimitsCountCharacters(t *testing.T) {
	helper := newAdminRiskTestHelper(t, "admin-risk-event-text")
	db := helper.DBManager.DB
	app := newAdminRiskTestApp("admin", "admin")
	app.Post("/events", handleCreateRiskEvent(helper))
	limits := map[string]int{"source": 64, "actorUserId": 64, "targetUserId": 64, "ip": 128, "action": 128, "reason": 300}
	payload := func(long string) map[string]string {
		out := map[string]string{}
		for field, limit := range limits {
			out[field] = strings.Repeat("险", limit)
		}
		if long != "" {
			out[long] += "险"
		}
		return out
	}

	for field := range limits {
		status, reply := requestAdminRiskHandler(t, app, http.MethodPost, "/events", payload(field))
		if status != http.StatusBadRequest || !strings.Contains(reply, field+" exceeds max length") {
			t.Errorf("%s above its limit: %d %s", field, status, reply)
		}
	}
	if got := db.RiskEvent.Query().CountX(t.Context()); got != 0 {
		t.Fatalf("text above the limit created %d events", got)
	}

	if status, reply := requestAdminRiskHandler(t, app, http.MethodPost, "/events", payload("")); status != http.StatusOK {
		t.Fatalf("every field at its limit: %d %s", status, reply)
	}
	row := db.RiskEvent.Query().OnlyX(t.Context())
	for field, stored := range map[string]*string{"source": &row.Source, "actorUserId": row.ActorUserID, "targetUserId": row.TargetUserID, "ip": row.IP, "action": row.Action, "reason": row.Reason} {
		if stored == nil || *stored != strings.Repeat("险", limits[field]) {
			t.Errorf("%s was not stored unchanged", field)
		}
	}
}

func TestRiskRuleTextLimitsCountCharacters(t *testing.T) {
	helper := newAdminRiskTestHelper(t, "admin-risk-rule-text")
	db := helper.DBManager.DB
	app := newAdminRiskTestApp("super", "super_admin")
	app.Put("/rules", handleUpsertRiskRules(helper))
	key := strings.Repeat("则", 64)
	put := func(rules ...map[string]any) (int, string) {
		t.Helper()
		return requestAdminRiskHandler(t, app, http.MethodPut, "/rules", map[string]any{"rules": rules})
	}

	// The second rule is refused, so the first one must not be saved either.
	first := map[string]any{"key": "first"}
	for _, tc := range []struct {
		rule map[string]any
		want string
	}{
		{map[string]any{"key": " "}, "rule key is required"},
		{map[string]any{"key": key + "则"}, "rule key exceeds max length"},
		{map[string]any{"key": key, "description": strings.Repeat("述", 301)}, "description exceeds max length"},
	} {
		status, reply := put(first, tc.rule)
		if status != http.StatusBadRequest || !strings.Contains(reply, tc.want) {
			t.Errorf("want %q, got %d %s", tc.want, status, reply)
		}
	}
	if got := db.RiskRule.Query().CountX(t.Context()); got != 0 {
		t.Fatalf("refused requests saved %d rules", got)
	}

	// The first round creates the rule, the second one changes it.
	for _, char := range []string{"述", "改"} {
		description := strings.Repeat(char, 300)
		if status, reply := put(map[string]any{"key": key, "description": description}); status != http.StatusOK {
			t.Fatalf("texts at their limits: %d %s", status, reply)
		}
		row := db.RiskRule.Query().OnlyX(t.Context())
		if row.RuleKey != key || row.Description == nil || *row.Description != description {
			t.Fatal("rule was not stored unchanged")
		}
	}
}

func TestRiskRulesAreForSuperAdminsOnly(t *testing.T) {
	helper := newAdminRiskTestHelper(t, "admin-risk-rules-roles")
	seedAdminRiskUser(t, helper.DBManager.DB, "admin", userSchema.RoleAdmin)
	seedAdminRiskUser(t, helper.DBManager.DB, "super", userSchema.RoleSuperAdmin)
	for _, tc := range []struct {
		actor, role, path string
		want              int
	}{
		{"admin", "admin", "/risk/rules", http.StatusForbidden},
		{"super", "super_admin", "/risk/rules", http.StatusOK},
		{"admin", "admin", "/risk/events", http.StatusOK},
	} {
		app := newAdminRiskTestApp(tc.actor, tc.role)
		RegisterAdminRiskRoutes(helper, app)
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, tc.path, nil))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s reading %s got %d, want %d", tc.actor, tc.path, resp.StatusCode, tc.want)
		}
	}
}
