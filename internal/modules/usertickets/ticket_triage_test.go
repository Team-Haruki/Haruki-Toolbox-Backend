package usertickets

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/tickets"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/tickettriage"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/gofiber/fiber/v3"

	_ "github.com/lib/pq"
)

type runtimeStore struct {
	runtimeconfig.Store
	load func(context.Context) (runtimeconfig.Snapshot, bool, error)
}

func (s runtimeStore) Load(ctx context.Context) (runtimeconfig.Snapshot, bool, error) {
	return s.load(ctx)
}

// Whatever is wrong with the first look at tickets, a ticket is created all the
// same, and in time.
func TestPostgresTicketIsCreatedDespiteTriageFaults(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte("key-0123456789abcdef"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := config.DefaultTicketTriage()
	settings.Enabled, settings.BaseURL, settings.Model, settings.APIKeyFile = true, "https://127.0.0.1:1/v1", "a-model", keyFile
	triageConfig, err := tickettriage.ParseConfig(settings)
	if err != nil {
		t.Fatal(err)
	}
	mode := func(mode runtimeconfig.TicketTriageMode) func(context.Context) (runtimeconfig.Snapshot, bool, error) {
		return func(context.Context) (runtimeconfig.Snapshot, bool, error) {
			return runtimeconfig.Snapshot{TicketTriageMode: mode}, true, nil
		}
	}
	for _, tc := range []struct {
		name    string
		load    func(context.Context) (runtimeconfig.Snapshot, bool, error)
		prepare func(*testing.T, *sql.DB)
		rows    int
	}{
		{"observe", mode(runtimeconfig.TicketTriageObserve), nil, 1},
		{"off", mode(runtimeconfig.TicketTriageOff), nil, 0},
		{"never_set", mode(""), nil, 0},
		{"mode_unreadable", func(context.Context) (runtimeconfig.Snapshot, bool, error) {
			return runtimeconfig.Snapshot{}, false, io.ErrUnexpectedEOF
		}, nil, 0},
		{"mode_slow", func(ctx context.Context) (runtimeconfig.Snapshot, bool, error) {
			<-ctx.Done()
			return runtimeconfig.Snapshot{}, false, ctx.Err()
		}, nil, 0},
		{"table_missing", mode(runtimeconfig.TicketTriageObserve), func(t *testing.T, db *sql.DB) {
			if _, err := db.ExecContext(t.Context(), "ALTER TABLE ticket_triages RENAME TO elsewhere"); err != nil {
				t.Fatal(err)
			}
		}, -1},
		{"table_locked", mode(runtimeconfig.TicketTriageObserve), func(t *testing.T, db *sql.DB) {
			tx, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = tx.Rollback() })
			if _, err := tx.ExecContext(t.Context(), "LOCK TABLE ticket_triages IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				t.Fatal(err)
			}
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool, err := sql.Open("postgres", pgtest.Schema(t, "HARUKI_TEST_UPLOAD_ANALYTICS_DSN"))
			if err != nil {
				t.Fatal(err)
			}
			db := postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", pool)))
			t.Cleanup(func() { _ = db.Close() })
			if err := db.Schema.Create(t.Context()); err != nil {
				t.Fatal(err)
			}
			triage := tickettriage.New(triageConfig, db, nil, runtimeconfig.New(runtimeconfig.Snapshot{}, runtimeStore{load: tc.load}), logger.NewLogger("test", "INFO", io.Discard))
			if tc.prepare != nil {
				tc.prepare(t, pool)
			}
			helper := &api.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{DB: db}}
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error { c.Locals("userID", "owner"); return c.Next() })
			app.Post("/tickets", handleCreateOwnTicket(helper, tickets.NotificationConfig{}, triage))
			req := httptest.NewRequest(http.MethodPost, "/tickets", strings.NewReader(`{"subject":"New ticket","message":"Example report"}`))
			req.Header.Set("Content-Type", "application/json")
			started := time.Now()
			resp, err := app.Test(req, fiber.TestConfig{Timeout: 20 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusOK || strings.Contains(strings.ToLower(string(body)), "triage") {
				t.Errorf("status %d, %v: %s", resp.StatusCode, err, body)
			}
			if took := time.Since(started); took > 3*time.Second {
				t.Errorf("the ticket took %s", took)
			}
			created := db.Ticket.Query().OnlyX(t.Context())
			if messages := created.QueryMessages().CountX(t.Context()); messages != 1 {
				t.Errorf("%d messages", messages)
			}
			if tc.rows < 0 {
				return
			}
			if rows := db.TicketTriage.Query().CountX(t.Context()); rows != tc.rows {
				t.Errorf("%d rows, want %d", rows, tc.rows)
			}
		})
	}
}
