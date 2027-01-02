package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestTicketTriageSettings(t *testing.T) {
	want := DefaultTicketTriage()
	if want.Enabled {
		t.Error("the first look at tickets is on by default")
	}
	want.Parameters = map[string]any{}
	if cfg, err := Load("../haruki-toolbox-configs.example.yaml"); err != nil || !reflect.DeepEqual(cfg.TicketTriage, want) {
		t.Fatalf("example ticket_triage = %+v (err %v), want %+v", cfg.TicketTriage, err, want)
	}

	// A key that is left out keeps its default; a value that makes no sense is
	// for the validation at the start.
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(path, []byte("ticket_triage:\n  enabled: true\n  model: a\n  daily_limit: 0\n  parameters:\n    enable_thinking: false\n    thinking: {type: disabled}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want.Enabled, want.Model, want.DailyLimit = true, "a", 0
	want.Parameters = map[string]any{"enable_thinking": false, "thinking": map[string]any{"type": "disabled"}}
	if cfg, err := Load(path); err != nil || !reflect.DeepEqual(cfg.TicketTriage, want) {
		t.Fatalf("ticket_triage = %+v (err %v), want %+v", cfg.TicketTriage, err, want)
	}

	t.Setenv("TICKET_TRIAGE_ENABLED", "false")
	t.Setenv("TICKET_TRIAGE_BASE_URL", "https://model.example.test/v1")
	t.Setenv("TICKET_TRIAGE_MODEL", "b")
	t.Setenv("TICKET_TRIAGE_API_KEY_FILE", "/run/secrets/key")
	t.Setenv("TICKET_TRIAGE_RESPONSE_FORMAT", "json_object")
	t.Setenv("TICKET_TRIAGE_PARAMETERS", `{"reasoning":{"effort":"none"}}`)
	t.Setenv("TICKET_TRIAGE_TIMEOUT_SECONDS", "10")
	t.Setenv("TICKET_TRIAGE_DAILY_LIMIT", "20")
	t.Setenv("TICKET_TRIAGE_PER_USER_DAILY_LIMIT", "2")
	want = TicketTriageConfig{
		BaseURL: "https://model.example.test/v1", Model: "b", APIKeyFile: "/run/secrets/key",
		ResponseFormat: "json_object", Parameters: map[string]any{"reasoning": map[string]any{"effort": "none"}}, TimeoutSeconds: 10, DailyLimit: 20, PerUserDailyLimit: 2,
	}
	if cfg, err := Load(path); err != nil || !reflect.DeepEqual(cfg.TicketTriage, want) {
		t.Fatalf("ticket_triage with environment = %+v (err %v), want %+v", cfg.TicketTriage, err, want)
	}

	t.Setenv("TICKET_TRIAGE_PARAMETERS", "")
	if cfg, err := Load(path); err != nil || len(cfg.TicketTriage.Parameters) != 0 {
		t.Errorf("an empty variable left the parameters %v (err %v)", cfg.TicketTriage.Parameters, err)
	}
	for _, wrong := range []string{"enable_thinking", "[1]", "null", `{"a":`} {
		t.Setenv("TICKET_TRIAGE_PARAMETERS", wrong)
		if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "TICKET_TRIAGE_PARAMETERS") || strings.Contains(err.Error(), wrong) {
			t.Errorf("parameters %s: %v", wrong, err)
		}
	}
}
