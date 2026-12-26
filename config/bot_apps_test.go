package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Registering apps is off unless it is switched on, whatever the switch for new
// bots says.
func TestBotAppRegistrationIsASwitchOfItsOwn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(path, []byte("haruki_bot:\n  enable_registration: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if cfg, err := Load(path); err != nil || !cfg.HarukiBot.EnableRegistration || cfg.HarukiBot.EnableAppRegistration {
		t.Fatalf("default: %+v, %v", cfg.HarukiBot, err)
	}
	const name = "HARUKI_BOT_ENABLE_APP_REGISTRATION"
	t.Setenv("HARUKI_BOT_ENABLE_REGISTRATION", "false")
	t.Setenv(name, "true")
	if cfg, err := Load(path); err != nil || cfg.HarukiBot.EnableRegistration || !cfg.HarukiBot.EnableAppRegistration {
		t.Fatalf("switched on: %+v, %v", cfg.HarukiBot, err)
	}
	t.Setenv(name, "perhaps")
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), name) {
		t.Fatalf("not a switch: %v", err)
	}
	if value, ok := readEnvExample(t, "../.env.example")[name]; !ok || value != "false" {
		t.Errorf(".env.example: %q (present %v)", value, ok)
	}
	if compose, err := os.ReadFile("../docker-compose.yml"); err != nil || !strings.Contains(string(compose), name+": ${"+name+":-false}") {
		t.Errorf("docker-compose.yml does not pass %s on (%v)", name, err)
	}
}
