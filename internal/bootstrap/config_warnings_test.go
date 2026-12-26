package bootstrap

import (
	"strings"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
)

func TestConfigurationWarnings(t *testing.T) {
	var cfg harukiConfig.Config
	cfg.Backend.AccessLog = "${status} ${path} ${clientRequestID}\n"
	got := strings.Join(configurationWarnings(cfg), "\n")
	for _, setting := range []string{"backend.enable_trust_proxy", "HYDRA_GRANT_STORE_URL", "KRATOS_RECOVERY_HOOK_TOKEN_SHA256", "backend.access_log has no ${requestID}"} {
		if !strings.Contains(got, setting) {
			t.Errorf("no warning about %s: %s", setting, got)
		}
	}
	cfg.Backend.AccessLog = "${status} ${path} ${requestID}\n"
	cfg.Backend.EnableTrustProxy = true
	cfg.OAuth2.HydraGrantStoreURL = "postgres://hydra_grants:secret@db.example.test/hydra"
	cfg.UserSystem.KratosRecoveryTokenSHA256 = strings.Repeat("ab", 32)
	for _, format := range []string{cfg.Backend.AccessLog, ""} { // empty writes no access log
		cfg.Backend.AccessLog = format
		if got := configurationWarnings(cfg); len(got) != 0 {
			t.Errorf("warnings for a complete configuration: %v", got)
		}
	}
}
