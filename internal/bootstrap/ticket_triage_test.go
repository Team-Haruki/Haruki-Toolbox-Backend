package bootstrap

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
)

func TestBuildRefusesInvalidTicketTriageBeforeAcquiringResources(t *testing.T) {
	cfg := validDeviceFlowTestConfig(t)
	cfg.OAuth2.DeviceFlow.Enabled = false
	cfg.UserSystem.KratosPublicURL = "http://kratos:4433"
	cfg.UserSystem.KratosAdminURL = "http://kratos:4434"
	cfg.GameData.URL = "postgres://unused"
	key := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(key, []byte("first-key second-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg.TicketTriage.Enabled = true
	cfg.TicketTriage.BaseURL = "https://model.example.test/v1"
	cfg.TicketTriage.Model = "a-model"
	cfg.TicketTriage.APIKeyFile = key
	_, err := Build(cfg)
	if err == nil || !strings.Contains(err.Error(), "ticket_triage.api_key_file") || strings.Contains(err.Error(), "first-key") {
		t.Fatalf("Build err = %v, want an error about the key file without what it holds", err)
	}
}

// Tx.Attempt sends two statements at once, which the connections of the real pool
// have to pass on as they are.
func TestPostgresAttemptThroughTheToolboxPool(t *testing.T) {
	pool, err := openToolboxSQLDB("postgres", pgtest.Schema(t, "HARUKI_TEST_UPLOAD_ANALYTICS_DSN"), 2, 2)
	if err != nil {
		t.Fatal(err)
	}
	db := postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", pool)))
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Tx(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	create := func(id string) error {
		return tx.Ticket.Create().SetTicketID(id).SetCreatorUserID("owner").SetSubject(id).Exec(t.Context())
	}
	for _, tc := range []struct {
		id    string
		fails bool
	}{{"first", false}, {"first", true}, {"second", false}} {
		err := tx.Attempt(t.Context(), time.Second, func() error { return create(tc.id) })
		if (err != nil) != tc.fails || tc.fails && !postgresql.IsConstraintError(err) {
			t.Errorf("%s: %v", tc.id, err)
		}
	}
	if err := errors.Join(create("third"), tx.Commit()); err != nil {
		t.Fatal(err)
	}
	if got := db.Ticket.Query().CountX(t.Context()); got != 3 {
		t.Errorf("%d tickets", got)
	}
}
