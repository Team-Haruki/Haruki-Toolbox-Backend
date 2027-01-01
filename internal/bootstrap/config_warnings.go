package bootstrap

import (
	"strings"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
)

// configurationWarnings lists settings that are valid but take away something
// an operator would otherwise notice only later.
func configurationWarnings(cfg harukiConfig.Config) []string {
	var warnings []string
	if !cfg.Backend.EnableTrustProxy {
		warnings = append(warnings, "backend.enable_trust_proxy is off: behind a reverse proxy all clients appear under its address and share every limit that counts by address. Turn it on and put the exact address of the edge proxy into backend.trusted_proxies; leave it off only when clients connect directly")
	}
	if strings.TrimSpace(cfg.OAuth2.HydraGrantStoreURL) == "" {
		warnings = append(warnings, "oauth2.hydra_grant_store_url (HYDRA_GRANT_STORE_URL) is not set: revoking all grants of an OAuth2 client and enabling a disabled client will be refused, and disabling one stays incomplete")
	}
	if cfg.Backend.AccessLog != "" && !strings.Contains(cfg.Backend.AccessLog, "${"+accessLogRequestIDTag+"}") {
		warnings = append(warnings, "backend.access_log has no ${"+accessLogRequestIDTag+"}: its lines cannot be matched with the X-Request-ID of an answer, the system log or the upload log")
	}
	if strings.TrimSpace(cfg.UserSystem.KratosRecoveryTokenSHA256) == "" {
		warnings = append(warnings, "user_system.kratos_recovery_hook_token_sha256 (KRATOS_RECOVERY_HOOK_TOKEN_SHA256) is not set: Kratos gets no answer when it asks about an account recovery, and refuses it; nobody gets a mail about a changed address or sign-in method")
	}
	return warnings
}
