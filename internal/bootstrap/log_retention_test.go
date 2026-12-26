package bootstrap

import (
	"strings"
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
)

func TestBuildRefusesLogRetentionPeriodsItCannotMean(t *testing.T) {
	for name, set := range map[string]func(*harukiConfig.LogRetentionConfig, int){
		"upload_logs_days":         func(days *harukiConfig.LogRetentionConfig, value int) { days.UploadLogsDays = value },
		"system_logs_upload_days":  func(days *harukiConfig.LogRetentionConfig, value int) { days.SystemLogsUploadDays = value },
		"system_logs_days":         func(days *harukiConfig.LogRetentionConfig, value int) { days.SystemLogsDays = value },
		"risk_events_days":         func(days *harukiConfig.LogRetentionConfig, value int) { days.RiskEventsDays = value },
		"bot_security_alerts_days": func(days *harukiConfig.LogRetentionConfig, value int) { days.BotSecurityAlertsDays = value },
	} {
		for _, value := range []int{-1, maxLogRetentionDays + 1} {
			cfg := validDeviceFlowTestConfig(t)
			cfg.UserSystem.KratosPublicURL = "http://kratos:4433"
			cfg.UserSystem.KratosAdminURL = "http://kratos:4434"
			set(&cfg.LogRetention, value)
			if _, err := Build(cfg); err == nil || !strings.Contains(err.Error(), "log_retention."+name) {
				t.Errorf("%s=%d: Build err = %v", name, value, err)
			}
			set(&cfg.LogRetention, 0)
			if err := validateLogRetentionConfig(cfg); err != nil {
				t.Errorf("%s=0: %v", name, err)
			}
		}
	}
}

func TestBotRegistrationNeedsARealSigningToken(t *testing.T) {
	for token, valid := range map[string]bool{"": false, "  ": false, "change-me-sign-token": false, "fixture-signing-token": true} {
		cfg := harukiConfig.Config{}
		cfg.HarukiBot.CredentialSignToken = token
		if err := validateBotRegistrationConfig(cfg); err != nil {
			t.Errorf("%q while the registration is off: %v", token, err)
		}
		cfg.HarukiBot.EnableRegistration = true
		if err := validateBotRegistrationConfig(cfg); (err == nil) != valid {
			t.Errorf("%q: %v", token, err)
		}
	}
}
