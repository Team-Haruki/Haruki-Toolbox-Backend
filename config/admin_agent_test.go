package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestAdminAgentDefaultsAndEnv(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	load := func(content string) Config {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		return cfg
	}
	if got := load("{}\n").AdminAgent; got.Enabled || len(got.AllowedUserIDs) != 0 {
		t.Fatalf("default = %+v, want off", got)
	}
	const content = "admin_agent:\n  enabled: true\n  allowed_user_ids: [\"1\", \"2\"]\n  official_bot_qq: [\"10001\"]\n"
	if got := load(content).AdminAgent; !got.Enabled || !slices.Equal(got.AllowedUserIDs, []string{"1", "2"}) || !slices.Equal(got.OfficialBotQQ, []string{"10001"}) {
		t.Fatalf("yaml = %+v", got)
	}
	t.Setenv("ADMIN_AGENT_ENABLED", "false")
	t.Setenv("ADMIN_AGENT_ALLOWED_USER_IDS", "3, 4,")
	t.Setenv("ADMIN_AGENT_OFFICIAL_BOT_QQ", "10002,10003")
	if got := load(content).AdminAgent; got.Enabled || !slices.Equal(got.AllowedUserIDs, []string{"3", "4"}) || !slices.Equal(got.OfficialBotQQ, []string{"10002", "10003"}) {
		t.Fatalf("env = %+v", got)
	}
}

// The example config, .env.example and compose ship the support agent disabled.
func TestExampleConfigAdminAgentDisabled(t *testing.T) {
	cfg, err := Load("../haruki-toolbox-configs.example.yaml")
	if err != nil {
		t.Fatalf("load example config: %v", err)
	}
	if got := cfg.AdminAgent; got.Enabled || len(got.AllowedUserIDs) != 0 || len(got.OfficialBotQQ) != 0 {
		t.Fatalf("example = %+v, want off", got)
	}
	contents, err := os.ReadFile("../docker-compose.yml")
	if err != nil {
		t.Fatalf("read compose: %v", err)
	}
	var compose struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(contents, &compose); err != nil {
		t.Fatalf("parse compose: %v", err)
	}
	example := readEnvExample(t, "../.env.example")
	for name, want := range map[string][2]string{
		"ADMIN_AGENT_ENABLED":          {"false", "${ADMIN_AGENT_ENABLED:-false}"},
		"ADMIN_AGENT_ALLOWED_USER_IDS": {"", "${ADMIN_AGENT_ALLOWED_USER_IDS:-}"},
		"ADMIN_AGENT_OFFICIAL_BOT_QQ":  {"", "${ADMIN_AGENT_OFFICIAL_BOT_QQ:-}"},
	} {
		if value, ok := example[name]; !ok || value != want[0] {
			t.Errorf(".env.example %s = %q (present %v), want %q", name, value, ok, want[0])
		}
		if got := compose.Services["backend"].Environment[name]; got != want[1] {
			t.Errorf("compose %s = %q, want %q", name, got, want[1])
		}
	}
}
