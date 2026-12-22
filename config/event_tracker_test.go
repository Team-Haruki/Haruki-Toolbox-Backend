package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEventTrackerBindingCheckToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(path, []byte("event_tracker:\n  binding_check_token_sha256: from-yaml\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Load(path); err != nil || cfg.EventTracker.BindingCheckTokenSHA256 != "from-yaml" {
		t.Fatalf("yaml value = %q, err %v", cfg.EventTracker.BindingCheckTokenSHA256, err)
	}
	t.Setenv("EVENT_TRACKER_BINDING_CHECK_TOKEN_SHA256", "from-env")
	if cfg, err := Load(path); err != nil || cfg.EventTracker.BindingCheckTokenSHA256 != "from-env" {
		t.Fatalf("env value = %q, err %v", cfg.EventTracker.BindingCheckTokenSHA256, err)
	}
}

// The shipped files leave the binding check off and pass its variable on.
func TestExampleConfigBindingCheckDisabled(t *testing.T) {
	cfg, err := Load("../haruki-toolbox-configs.example.yaml")
	if err != nil {
		t.Fatalf("load example config: %v", err)
	}
	if cfg.EventTracker.BindingCheckTokenSHA256 != "" {
		t.Fatalf("example binding_check_token_sha256 = %q, want empty", cfg.EventTracker.BindingCheckTokenSHA256)
	}
	const name = "EVENT_TRACKER_BINDING_CHECK_TOKEN_SHA256"
	if value, ok := readEnvExample(t, "../.env.example")[name]; !ok || value != "" {
		t.Fatalf(".env.example %s = %q (present %v), want present and empty", name, value, ok)
	}
	compose, err := os.ReadFile("../docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(compose), name+": ${"+name+":-}\n") {
		t.Fatalf("docker-compose.yml does not pass %s to the backend", name)
	}
}
