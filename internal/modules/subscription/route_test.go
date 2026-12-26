package subscription

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	apiHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
	goredis "github.com/redis/go-redis/v9"
)

// The bot has to know whether to correct a registration or to send it again.
func TestRegisteringABirthdayMonitorTellsAFailureFromAWrongRequest(t *testing.T) {
	const unavailable = "birthday monitors are unavailable"
	valid := fmt.Sprintf(`{"subscription_version":"v1","region":"jp","uid":"123","material_ids":[12],"expires_at":%d}`, time.Now().Add(time.Hour).Unix())
	for name, tc := range map[string]struct {
		body                string
		noDatabase, noRedis bool
		status              int
		answer              string
	}{
		"registered":     {body: valid, status: http.StatusOK, answer: `"status":"ok"`},
		"without an end": {body: `{"subscription_version":"v1","region":"jp","uid":"123","material_ids":[12]}`, status: http.StatusBadRequest, answer: "expires_at must be in the future"},
		"no JSON":        {body: `{`, status: http.StatusBadRequest, answer: "invalid request payload"},
		"no database":    {body: valid, noDatabase: true, status: http.StatusServiceUnavailable, answer: unavailable},
		"no Redis":       {body: valid, noRedis: true, status: http.StatusServiceUnavailable, answer: unavailable},
	} {
		t.Run(name, func(t *testing.T) {
			db := enttest.Open(t, "sqlite3", "file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared&_fk=1")
			t.Cleanup(func() { _ = db.Close() })
			server := miniredis.RunT(t)
			client := goredis.NewClient(&goredis.Options{Addr: server.Addr(), MaxRetries: -1})
			t.Cleanup(func() { _ = client.Close() })
			if tc.noDatabase {
				_ = db.Close()
			}
			if tc.noRedis {
				server.Close()
			}
			app := fiber.New()
			app.Put("/:subscription_id", handleUpsertBirthdayMonitor(&apiHelper.HarukiToolboxRouterHelpers{
				DBManager: &database.HarukiToolboxDBManager{DB: db, Redis: &harukiRedis.HarukiRedisManager{Redis: client}},
			}))
			req := httptest.NewRequest(http.MethodPut, "/subscription-1", strings.NewReader(tc.body))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			resp, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			answer, err := io.ReadAll(resp.Body)
			if err != nil {
				t.Fatal(err)
			}
			if resp.StatusCode != tc.status || !strings.Contains(string(answer), tc.answer) {
				t.Fatalf("status %d: %s; want %d, %s", resp.StatusCode, answer, tc.status, tc.answer)
			}
			if tc.status == http.StatusServiceUnavailable && string(answer) != unavailable {
				t.Fatalf("the answer has more than it should: %s", answer)
			}
		})
	}
}
