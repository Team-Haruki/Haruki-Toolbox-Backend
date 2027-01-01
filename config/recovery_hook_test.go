package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRecoveryHookToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("user_system:\n  kratos_recovery_hook_token_sha256: \"from-file\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"from-file", "from-environment"} {
		if want == "from-environment" {
			t.Setenv("KRATOS_RECOVERY_HOOK_TOKEN_SHA256", want)
		}
		cfg, err := Load(path)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.UserSystem.KratosRecoveryTokenSHA256 != want {
			t.Errorf("token = %q, want %q", cfg.UserSystem.KratosRecoveryTokenSHA256, want)
		}
	}
	// Compose refuses to start with these, so nobody runs with an example value.
	example := readEnvExample(t, "../.env.example")
	for _, name := range []string{"KRATOS_RECOVERY_HOOK_TOKEN", "KRATOS_RECOVERY_HOOK_TOKEN_SHA256"} {
		if value, ok := example[name]; !ok || value != "" {
			t.Errorf(".env.example %s = %q (present %v), want present and empty", name, value, ok)
		}
	}
}
