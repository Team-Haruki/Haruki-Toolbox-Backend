package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func loadWarnings(t *testing.T, content string) []string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Warnings
}

func TestUnknownKeysAreReportedWithoutValues(t *testing.T) {
	t.Setenv("FIXTURE_PORT", "6380")
	// The text of a variable may look like configuration itself.
	t.Setenv("FIXTURE_SECRET", "first\n  hidden_key: second")
	const file = `redis:
  port: ${FIXTURE_PORT}
  pasword: fixture-value
  password: ${FIXTURE_SECRET}
uplod_limits:
  max_body_mib: 1
restore_suite:
  structures_file:
    any-name: file
`
	want := []string{
		`unknown key "pasword" in line 3 of the configuration file is ignored`,
		`unknown key "uplod_limits" in line 5 of the configuration file is ignored`,
	}
	if got := loadWarnings(t, file); !reflect.DeepEqual(got, want) {
		t.Fatalf("warnings = %q, want %q", got, want)
	}
}

func TestSecretsWithoutEffectAreReported(t *testing.T) {
	const file = `mongodb:
  private_api_secret: "%s"
webhook:
  jwt_secret: "%s"
`
	for _, unset := range []string{"", "Bearer ", "Bearer"} {
		if got := loadWarnings(t, strings.Replace(strings.Replace(file, "%s", unset, 1), "%s", "", 1)); len(got) != 0 {
			t.Errorf("warnings without secrets (%q): %q", unset, got)
		}
	}
	got := loadWarnings(t, strings.ReplaceAll(file, "%s", "fixture-value"))
	if len(got) != 2 || !strings.HasPrefix(got[0], "PRIVATE_API_SECRET ") || !strings.HasPrefix(got[1], "WEBHOOK_JWT_SECRET ") {
		t.Fatalf("warnings = %q", got)
	}
	t.Setenv("PRIVATE_API_SECRET", "Bearer fixture-value")
	t.Setenv("WEBHOOK_JWT_SECRET", "fixture-value")
	if fromEnvironment := loadWarnings(t, ""); !reflect.DeepEqual(fromEnvironment, got) {
		t.Fatalf("warnings = %q, want %q", fromEnvironment, got)
	}
	if strings.Contains(strings.Join(got, " "), "fixture-value") {
		t.Fatalf("a warning contains the secret: %q", got)
	}
}

func TestExampleConfigurationHasNoWarnings(t *testing.T) {
	content, err := os.ReadFile("../haruki-toolbox-configs.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got := loadWarnings(t, string(content)); len(got) != 0 {
		t.Fatalf("warnings of the example = %q", got)
	}
}
