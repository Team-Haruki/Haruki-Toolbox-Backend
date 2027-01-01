package bootstrap

import (
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	entsql "entgo.io/ent/dialect/sql"
	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

// Every start migrates all databases, and the bot database belongs to another
// service as well. What was added there by hand has to survive a start.
func TestStartKeepsWhatTheSchemaDoesNotKnow(t *testing.T) {
	log := logger.NewLogger("Test", "ERROR", nil)
	for _, test := range []struct {
		name, table string
		start       func(*testing.T, harukiConfig.Config, *sql.DB) error
		own         []string // constraints that a start creates itself
	}{
		{"toolbox", "game_account_bindings", func(t *testing.T, cfg harukiConfig.Config, db *sql.DB) error {
			err := prepareToolboxDatabase(cfg, postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", db))), log)
			if err == nil || !strings.Contains(err.Error(), "validate upload grant schema") {
				return fmt.Errorf("the start got past the checks that look only at the schema public, or failed before: %w", err)
			}
			return ensureCanonicalGameAccountBindings(t.Context(), db, true) // the step after them
		}, []string{canonicalBindingConstraint}},
		{"bot", "user", func(_ *testing.T, cfg harukiConfig.Config, _ *sql.DB) error {
			resources, owner := &applicationResources{logger: log, databaseManager: &database.HarukiToolboxDBManager{}}, new(Application)
			err := resources.acquireBotDatabase(cfg, owner)
			if resources.botSQLDB != nil {
				_ = resources.botSQLDB.Close()
			}
			return err
		}, nil},
		{"identity state", "login_records", func(_ *testing.T, cfg harukiConfig.Config, _ *sql.DB) error {
			resources, owner := &applicationResources{logger: log}, new(Application)
			err := resources.acquireIdentityStore(cfg, owner)
			if resources.identitySQLDB != nil {
				_ = resources.identitySQLDB.Close()
			}
			return err
		}, nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			var cfg harukiConfig.Config
			cfg.Backend.AutoMigrate = true
			cfg.UserSystem.DBType = "postgres"
			cfg.HarukiBot.DBURL = pgtest.Schema(t, "HARUKI_TEST_UPLOAD_ANALYTICS_DSN")
			cfg.IDP.DBURL = cfg.HarukiBot.DBURL
			db, err := sql.Open("postgres", cfg.HarukiBot.DBURL)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			start := func() {
				t.Helper()
				if err := test.start(t, cfg, db); err != nil {
					t.Fatal(err)
				}
			}
			exec := func(statement string) {
				t.Helper()
				if _, err := db.ExecContext(t.Context(), statement); err != nil {
					t.Fatal(err)
				}
			}
			names := func(query string) (names []string) {
				t.Helper()
				rows, err := db.QueryContext(t.Context(), query, test.table)
				if err != nil {
					t.Fatal(err)
				}
				defer rows.Close()
				for rows.Next() {
					var name string
					if err := rows.Scan(&name); err != nil {
						t.Fatal(err)
					}
					names = append(names, name)
				}
				if err := rows.Err(); err != nil {
					t.Fatal(err)
				}
				return names
			}
			const checks = `SELECT conname FROM pg_constraint WHERE conrelid = to_regclass(quote_ident($1)) AND contype = 'c' ORDER BY 1`

			start()
			exec(`ALTER TABLE "` + test.table + `" ADD COLUMN by_hand text, ADD CONSTRAINT by_hand_check CHECK (by_hand <> 'x')`)
			exec(`CREATE INDEX by_hand_index ON "` + test.table + `" (by_hand)`)
			start()
			if got, want := names(checks), append([]string{"by_hand_check"}, test.own...); !slices.Equal(got, want) {
				t.Errorf("CHECK constraints after a start: %v, want %v", got, want)
			}
			if got := names(`SELECT indexname FROM pg_indexes WHERE schemaname = current_schema() AND tablename = $1 AND indexname = 'by_hand_index'`); len(got) != 1 {
				t.Error("the index is gone")
			}
		})
	}
}

// Leaving unknown constraints alone must not stop a start from adding one that
// the schema declares.
func TestStartAddsADeclaredConstraint(t *testing.T) {
	db, err := sql.Open("postgres", pgtest.Schema(t, "HARUKI_TEST_UPLOAD_ANALYTICS_DSN"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	client := postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", db)))
	const drop = `ALTER TABLE runtime_configurations DROP CONSTRAINT runtime_config_snapshot_object`
	for range 2 {
		if err := client.Schema.Create(t.Context(), keepUnknownSchema); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), drop); err != nil { // fails if it is not there
			t.Fatal(err)
		}
	}
}

func TestEveryMigrationKeepsWhatItDoesNotKnow(t *testing.T) {
	found := 0
	err := filepath.WalkDir("..", func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		source, err := os.ReadFile(path)
		for line := range strings.Lines(string(source)) {
			if strings.Contains(line, ".Schema.Create(") {
				found++
				if !strings.Contains(line, "keepUnknownSchema") {
					t.Errorf("%s: pass keepUnknownSchema: %s", path, strings.TrimSpace(line))
				}
			}
		}
		return err
	})
	if err != nil || found == 0 {
		t.Fatalf("found %d migrations: %v", found, err)
	}
}
