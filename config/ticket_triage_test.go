package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTicketTriageSettings(t *testing.T) {
	want := DefaultTicketTriage()
	if want.Enabled {
		t.Error("the first look at tickets is on by default")
	}
	if cfg, err := Load("../haruki-toolbox-configs.example.yaml"); err != nil || cfg.TicketTriage != want {
		t.Fatalf("example ticket_triage = %+v (err %v), want %+v", cfg.TicketTriage, err, want)
	}

	// A key that is left out keeps its default; a value that makes no sense is
	// for the validation at the start.
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(path, []byte("ticket_triage:\n  enabled: true\n  model: a\n  daily_limit: 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want.Enabled, want.Model, want.DailyLimit = true, "a", 0
	if cfg, err := Load(path); err != nil || cfg.TicketTriage != want {
		t.Fatalf("ticket_triage = %+v (err %v), want %+v", cfg.TicketTriage, err, want)
	}

	t.Setenv("TICKET_TRIAGE_ENABLED", "false")
	t.Setenv("TICKET_TRIAGE_BASE_URL", "https://model.example.test/v1")
	t.Setenv("TICKET_TRIAGE_MODEL", "b")
	t.Setenv("TICKET_TRIAGE_API_KEY_FILE", "/run/secrets/key")
	t.Setenv("TICKET_TRIAGE_RESPONSE_FORMAT", "json_object")
	t.Setenv("TICKET_TRIAGE_TIMEOUT_SECONDS", "10")
	t.Setenv("TICKET_TRIAGE_DAILY_LIMIT", "20")
	t.Setenv("TICKET_TRIAGE_PER_USER_DAILY_LIMIT", "2")
	want = TicketTriageConfig{
		BaseURL: "https://model.example.test/v1", Model: "b", APIKeyFile: "/run/secrets/key",
		ResponseFormat: "json_object", TimeoutSeconds: 10, DailyLimit: 20, PerUserDailyLimit: 2,
	}
	if cfg, err := Load(path); err != nil || cfg.TicketTriage != want {
		t.Fatalf("ticket_triage with environment = %+v (err %v), want %+v", cfg.TicketTriage, err, want)
	}
}
