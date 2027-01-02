package bootstrap

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	config "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/uploadlog"
)

func TestCompileProxyPolicy(t *testing.T) {
	p, err := compileHarukiProxyPolicy(config.Config{})
	if err != nil || p == nil {
		t.Fatal(err)
	}
	cfg := config.Config{}
	cfg.HarukiProxy.V3ClientPolicy = &config.HarukiProxyClientPolicy{}
	if _, err := compileHarukiProxyPolicy(cfg); err == nil {
		t.Fatal("empty policy accepted")
	}
	cfg.HarukiProxy.V3ClientPolicy = &config.HarukiProxyClientPolicy{AllowedChannels: []string{"preview"}, MinimumVersions: map[string]string{"preview": "3.0.0-beta.1"}}
	if _, err := compileHarukiProxyPolicy(cfg); err == nil {
		t.Fatal("wrong channel floor accepted")
	}
}

// assertSchemaHint checks that a schema error names what is wrong and how to
// fix it without pointing at a repository file: the migration SQL lives in the
// operations docs, not in docs/.
func assertSchemaHint(t *testing.T, err error, wants ...string) {
	t.Helper()
	msg := err.Error()
	for _, want := range append(wants, "schema migration", "see the operations docs", "backend.auto_migrate") {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q does not mention %q", msg, want)
		}
	}
	if strings.Contains(msg, "docs/") || strings.Contains(msg, ".sql") {
		t.Errorf("error %q still points at a repository file", msg)
	}
}

func TestUploadSchemaValidation(t *testing.T) {
	wantInError := map[string][]string{
		"missing":  {"upload_logs.client_version", "HarukiProxy v3", "upload-grants"},
		"not-null": {"upload_logs.game_user_id", "upload_logs.toolbox_user_id", "nullable", "HarukiProxy v3"},
	}
	for _, tc := range []string{"valid", "missing", "not-null"} {
		t.Run(tc, func(t *testing.T) {
			client, mock := newBootstrapSQLMockClient(t)
			rows := sqlmock.NewRows([]string{"column_name", "is_nullable"})
			for _, name := range uploadlog.Columns {
				if tc == "missing" && name == "client_version" {
					continue
				}
				nullable := "YES"
				if tc == "not-null" && name == "game_user_id" {
					nullable = "NO"
				}
				rows.AddRow(name, nullable)
			}
			mock.ExpectQuery(regexp.QuoteMeta(uploadLogColumnsSQL)).WillReturnRows(rows)
			err := validateUploadLogSchema(context.Background(), client)
			if (err == nil) != (tc == "valid") {
				t.Fatalf("unexpected schema validation: %v", err)
			}
			if err != nil {
				assertSchemaHint(t, err, wantInError[tc]...)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestWriteGrantSchemaRequiresBothPermissions(t *testing.T) {
	for _, count := range []int{0, 1, 2} {
		client, mock := newBootstrapSQLMockClient(t)
		mock.ExpectQuery("SELECT count").WillReturnRows(sqlmock.NewRows([]string{"count"}).AddRow(count))
		err := validateUploadGrantSchema(context.Background(), client)
		if (err == nil) != (count == 2) {
			t.Fatalf("columns %d: %v", count, err)
		}
		if err != nil {
			assertSchemaHint(t, err, "game_account_data_grants.can_read", "can_write", "upload-grants")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestFriendGroupLinkSchemaValidation(t *testing.T) {
	for _, present := range []bool{true, false} {
		client, mock := newBootstrapSQLMockClient(t)
		mock.ExpectQuery(regexp.QuoteMeta(checkFriendGroupLinkColumnSQL)).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(present))
		err := validateFriendGroupLinkSchema(context.Background(), client)
		if (err == nil) != present {
			t.Fatalf("present=%v: %v", present, err)
		}
		if err != nil {
			assertSchemaHint(t, err, "group_lists.url")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSocialLinkSchemaValidation(t *testing.T) {
	for _, present := range []bool{true, false} {
		client, mock := newBootstrapSQLMockClient(t)
		expectSchemaExistsQuery(mock, checkSocialLinkMovedAtColumnSQL, present)
		err := validateSocialLinkSchema(t.Context(), client)
		if (err == nil) != present {
			t.Fatalf("present=%v: %v", present, err)
		}
		if err != nil {
			assertSchemaHint(t, err, "social_platform_infos.moved_at", "nullable timestamptz")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSponsorDurationSchemaValidation(t *testing.T) {
	for _, present := range []bool{true, false} {
		client, mock := newBootstrapSQLMockClient(t)
		mock.ExpectQuery(regexp.QuoteMeta(checkSponsorDurationSchemaSQL)).WillReturnRows(sqlmock.NewRows([]string{"ok"}).AddRow(present))
		err := validateSponsorDurationSchema(context.Background(), client)
		if (err == nil) != present {
			t.Fatalf("present=%v: %v", present, err)
		}
		if err != nil {
			assertSchemaHint(t, err, "sponsor_afdian_orders", "sponsor duration schema migration")
		}
		if err := mock.ExpectationsWereMet(); err != nil {
			t.Fatal(err)
		}
	}
}
