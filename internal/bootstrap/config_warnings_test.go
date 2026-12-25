package bootstrap

import (
	"strings"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
)

func TestConfigurationWarnings(t *testing.T) {
	got := strings.Join(configurationWarnings(harukiConfig.Config{}), "\n")
	for _, setting := range []string{"backend.enable_trust_proxy", "HYDRA_GRANT_STORE_URL", "KRATOS_RECOVERY_HOOK_TOKEN_SHA256"} {
		if !strings.Contains(got, setting) {
			t.Errorf("no warning about %s: %s", setting, got)
		}
	}
	var cfg harukiConfig.Config
	cfg.Backend.EnableTrustProxy = true
	cfg.OAuth2.HydraGrantStoreURL = "postgres://hydra_grants:secret@db.example.test/hydra"
	cfg.UserSystem.KratosRecoveryTokenSHA256 = strings.Repeat("ab", 32)
	if got := configurationWarnings(cfg); len(got) != 0 {
		t.Errorf("warnings for a complete configuration: %v", got)
	}
}
