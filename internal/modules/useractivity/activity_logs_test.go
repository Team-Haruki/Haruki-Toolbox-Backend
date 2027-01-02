package useractivity

import (
	json "encoding/json/v2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	_ "github.com/mattn/go-sqlite3"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"

	"github.com/gofiber/fiber/v3"
)

func TestParseOwnActivityLogQueryFilters(t *testing.T) {
	now := time.Date(2026, time.March, 8, 12, 0, 0, 0, time.UTC)

	app := fiber.New()
	var parsed *ownActivityLogQueryFilters
	app.Get("/", func(c fiber.Ctx) error {
		parsed = nil
		filters, err := parseOwnActivityLogQueryFilters(c, now)
		if err != nil {
			if fiberErr, ok := err.(*fiber.Error); ok {
				return c.SendStatus(fiberErr.Code)
			}
			return c.SendStatus(fiber.StatusBadRequest)
		}
		parsed = filters
		return c.SendStatus(fiber.StatusNoContent)
	})

	t.Run("defaults", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusNoContent {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusNoContent)
		}
		if parsed == nil {
			t.Fatalf("parsed filters is nil")
		}
		if parsed.Page != defaultUserActivityLogPage {
			t.Fatalf("page = %d, want %d", parsed.Page, defaultUserActivityLogPage)
		}
		if parsed.PageSize != defaultUserActivityLogPageSize {
			t.Fatalf("pageSize = %d, want %d", parsed.PageSize, defaultUserActivityLogPageSize)
		}
		if parsed.Sort != defaultUserActivityLogSort {
			t.Fatalf("sort = %q, want %q", parsed.Sort, defaultUserActivityLogSort)
		}
		if !parsed.To.Equal(now) {
			t.Fatalf("to = %s, want %s", parsed.To, now)
		}
		if !parsed.From.Equal(now.Add(-defaultUserActivityLogWindowHours * time.Hour)) {
			t.Fatalf("from = %s, want %s", parsed.From, now.Add(-defaultUserActivityLogWindowHours*time.Hour))
		}
	})

	t.Run("valid custom filters", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/?from=2026-03-07T00:00:00Z&to=2026-03-08T00:00:00Z&action=user.oauth&result=success&page=2&page_size=20&sort=event_time_asc", nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusNoContent {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusNoContent)
		}
		if parsed == nil {
			t.Fatalf("parsed filters is nil")
		}
		if parsed.Action != "user.oauth" {
			t.Fatalf("action = %q, want %q", parsed.Action, "user.oauth")
		}
		if parsed.Result != harukiAPIHelper.SystemLogResultSuccess {
			t.Fatalf("result = %q, want %q", parsed.Result, harukiAPIHelper.SystemLogResultSuccess)
		}
		if parsed.Page != 2 || parsed.PageSize != 20 {
			t.Fatalf("unexpected paging: page=%d pageSize=%d", parsed.Page, parsed.PageSize)
		}
		if parsed.Sort != userActivityLogSortEventTimeAsc {
			t.Fatalf("sort = %q, want %q", parsed.Sort, userActivityLogSortEventTimeAsc)
		}
	})

	t.Run("invalid result", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/?result=ok", nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
		}
	})

	t.Run("invalid page_size", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/?page_size=999", nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
		}
	})

	t.Run("invalid action filter length", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/?action="+strings.Repeat("a", maxUserActivityLogActionFilterLength+1), nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
		}
	})

	t.Run("invalid time range", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/?from=2026-03-08T12:00:00Z&to=2026-03-08T11:00:00Z", nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusBadRequest {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusBadRequest)
		}
	})
}

func TestSanitizeOwnActivityMetadataMap(t *testing.T) {
	original := map[string]any{
		"sessionToken": "abc",
		"passwordHash": "def",
		"normal":       "ok",

		"previousOwnerUserID": "somebody-else",
		"nested": map[string]any{
			"previousOwnerUserID": "somebody-else",

			"refresh_token": "refresh",
			"note":          "nested-ok",
		},
		"list": []any{
			map[string]any{
				"authorization": "Bearer xxx",
				"plain":         "v",
			},
		},
		"long": strings.Repeat("x", maxUserActivityMetadataStringLength+10),
		"utf8": strings.Repeat("你", maxUserActivityMetadataStringLength/3+10),
	}

	got := sanitizeOwnActivityMetadataMap(original)
	if got["sessionToken"] != redactedMetadataValue {
		t.Fatalf("sessionToken should be redacted, got %#v", got["sessionToken"])
	}
	if got["passwordHash"] != redactedMetadataValue {
		t.Fatalf("passwordHash should be redacted, got %#v", got["passwordHash"])
	}

	nested, ok := got["nested"].(map[string]any)
	if !ok {
		t.Fatalf("nested should be map[string]any, got %#v", got["nested"])
	}
	if nested["refresh_token"] != redactedMetadataValue {
		t.Fatalf("refresh_token should be redacted, got %#v", nested["refresh_token"])
	}
	if _, has := got["previousOwnerUserID"]; has || nested["previousOwnerUserID"] != nil {
		t.Fatalf("the previous owner is shown: %#v", got)
	}
	if nested["note"] != "nested-ok" {
		t.Fatalf("nested.note should stay unchanged, got %#v", nested["note"])
	}

	list, ok := got["list"].([]any)
	if !ok || len(list) != 1 {
		t.Fatalf("list should contain one item, got %#v", got["list"])
	}
	listMap, ok := list[0].(map[string]any)
	if !ok {
		t.Fatalf("list[0] should be map[string]any, got %#v", list[0])
	}
	if listMap["authorization"] != redactedMetadataValue {
		t.Fatalf("authorization should be redacted, got %#v", listMap["authorization"])
	}
	if listMap["plain"] != "v" {
		t.Fatalf("plain should stay unchanged, got %#v", listMap["plain"])
	}

	longValue, ok := got["long"].(string)
	if !ok {
		t.Fatalf("long should be string, got %#v", got["long"])
	}
	if !strings.HasSuffix(longValue, "...") {
		t.Fatalf("long should be truncated with suffix, got %q", longValue)
	}

	utf8Value, ok := got["utf8"].(string)
	if !ok {
		t.Fatalf("utf8 should be string, got %#v", got["utf8"])
	}
	if !strings.HasSuffix(utf8Value, "...") {
		t.Fatalf("utf8 should be truncated with suffix, got %q", utf8Value)
	}
	if !utf8.ValidString(strings.TrimSuffix(utf8Value, "...")) {
		t.Fatalf("utf8 truncated value should remain valid UTF-8, got %q", utf8Value)
	}
}

func TestHandleListOwnActivityLogsRejectOtherUser(t *testing.T) {
	app := fiber.New()
	apiHelper := &harukiAPIHelper.HarukiToolboxRouterHelpers{}
	app.Get("/api/user/:toolbox_user_id/activity-logs", func(c fiber.Ctx) error {
		c.Locals("userID", "1001")
		c.Locals("userRole", "user")
		return handleListOwnActivityLogs(apiHelper)(c)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/user/2002/activity-logs", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusForbidden {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusForbidden)
	}

	var payload map[string]any
	if err := json.UnmarshalRead(resp.Body, &payload); err != nil {
		t.Fatalf("decode response failed: %v", err)
	}
	if payload["message"] != "you can only access your own activity logs" {
		t.Fatalf("message = %#v, want own activity logs error", payload["message"])
	}
}

func TestHandleListOwnActivityLogsDatabaseUnavailable(t *testing.T) {
	app := fiber.New()
	apiHelper := &harukiAPIHelper.HarukiToolboxRouterHelpers{}
	app.Get("/api/user/:toolbox_user_id/activity-logs", func(c fiber.Ctx) error {
		c.Locals("userID", "1001")
		c.Locals("userRole", "user")
		return handleListOwnActivityLogs(apiHelper)(c)
	})

	req := httptest.NewRequest(http.MethodGet, "/api/user/1001/activity-logs", nil)
	resp, err := app.Test(req)
	if err != nil {
		t.Fatalf("app.Test returned error: %v", err)
	}
	if resp.StatusCode != fiber.StatusInternalServerError {
		t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusInternalServerError)
	}
}

func TestOwnActivityLogsHideSponsorAdminNoteWithoutWritingMoreLogs(t *testing.T) {
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}}
	eventTime := time.Now().UTC().Add(-time.Minute)
	db.SystemLog.Create().SetEventTime(eventTime).SetAction("admin.sponsor.toolbox_access.update").SetActorType("admin").
		SetTargetType("user").SetTargetID("owner").SetMetadata(map[string]any{"note": "private fixture note", "status": "granted"}).ExecX(t.Context())
	db.SystemLog.Create().SetEventTime(eventTime).SetAction("other.account.activity").SetActorUserID("other").ExecX(t.Context())
	mailnotify.Record(t.Context(), db, "owner", mailnotify.RecordAccountRecovery, nil) // is for support
	app := fiber.New()
	app.Get("/:toolbox_user_id", func(c fiber.Ctx) error {
		c.Locals("userID", "owner")
		return c.Next()
	}, handleListOwnActivityLogs(helper))
	resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/owner", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("activity listing returned %d: %v", resp.StatusCode, err)
	}
	got := string(body)
	if !strings.Contains(got, "admin.sponsor.toolbox_access.update") || strings.Contains(got, "private fixture note") ||
		strings.Contains(got, "other.account.activity") || strings.Contains(got, mailnotify.RecordPrefix) {
		t.Fatalf("unexpected activity projection: %s", got)
	}
	if count := db.SystemLog.Query().CountX(t.Context()); count != 3 {
		t.Fatalf("activity read created more audit rows: %d", count)
	}
}
