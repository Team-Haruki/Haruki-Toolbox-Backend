package bootstrap

import (
	"bytes"
	"strings"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

func authProxyTestConfig() harukiConfig.Config {
	var cfg harukiConfig.Config
	cfg.UserSystem.KratosPublicURL = "https://kratos-public.example.test"
	cfg.UserSystem.KratosAdminURL = "https://kratos-admin.example.test"
	cfg.UserSystem.FrontendURL = "https://toolbox.example.test"
	cfg.UserSystem.AuthProxyEnabled = true
	cfg.UserSystem.AuthProxyTrustedHeader = "X-Auth-Proxy-Secret"
	cfg.UserSystem.AuthProxyTrustedValue = "the-new-shared-secret"
	cfg.UserSystem.AuthProxySubjectHeader = "X-Kratos-Identity-Id"
	cfg.UserSystem.AuthProxySessionHeader = "X-Auth-Proxy-Session-Id"
	return cfg
}

func TestValidatePreviousAuthProxySecret(t *testing.T) {
	cfg := authProxyTestConfig()
	for _, value := range []string{"", "  ", "the-old-shared-secret"} {
		cfg.UserSystem.AuthProxyPreviousTrustedValue = value
		if err := validateUserSystemConfig(cfg); err != nil {
			t.Errorf("previous secret %q refused: %v", value, err)
		}
	}
	for _, value := range []string{"too-short", "change-me-shared-secret"} {
		cfg.UserSystem.AuthProxyPreviousTrustedValue = value
		err := validateUserSystemConfig(cfg)
		if err == nil || !strings.Contains(err.Error(), "auth_proxy_previous_trusted_value") || strings.Contains(err.Error(), value) {
			t.Errorf("previous secret %q: err = %v, want an error that names the key only", value, err)
		}
	}
}

func TestPreviousAuthProxySecretIsAcceptedWithAWarning(t *testing.T) {
	cfg := authProxyTestConfig()
	warning := func() string {
		var logs bytes.Buffer
		warnAboutPreviousAuthProxySecret(cfg, harukiLogger.NewLogger("test", "INFO", &logs))
		return logs.String()
	}
	if newSessionHandler(cfg, nil, nil).AuthProxyTrustedValueMatches("the-old-shared-secret") || warning() != "" {
		t.Fatal("a secret that is not configured is accepted or warned about")
	}
	cfg.UserSystem.AuthProxyPreviousTrustedValue = "the-old-shared-secret"
	handler := newSessionHandler(cfg, nil, nil)
	for _, secret := range []string{"the-old-shared-secret", "the-new-shared-secret"} {
		if !handler.AuthProxyTrustedValueMatches(secret) {
			t.Errorf("%s is refused during the change", secret)
		}
	}
	got := warning()
	for _, name := range []string{"user_system.auth_proxy_previous_trusted_value", "AUTH_PROXY_PREVIOUS_TRUSTED_VALUE", "OATHKEEPER_PREVIOUS_SHARED_SECRET"} {
		if !strings.Contains(got, name) {
			t.Errorf("warning = %q, does not name %s", got, name)
		}
	}
	if strings.Contains(got, "shared-secret") {
		t.Fatalf("warning = %q, holds the secret", got)
	}
	cfg.UserSystem.AuthProxyEnabled = false
	if got := warning(); got != "" {
		t.Fatalf("warning without the auth proxy: %q", got)
	}
}
