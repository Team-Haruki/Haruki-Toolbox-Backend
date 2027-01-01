package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLogRetentionPeriods(t *testing.T) {
	want := LogRetentionConfig{UploadLogsDays: 180, SystemLogsUploadDays: 90, SystemLogsDays: 365, RiskEventsDays: 365, BotSecurityAlertsDays: 365}
	if cfg, err := Load("../haruki-toolbox-configs.example.yaml"); err != nil || cfg.LogRetention != want {
		t.Fatalf("example log_retention = %+v (err %v), want %+v", cfg.LogRetention, err, want)
	}

	// A key that is left out keeps its default; 0 is a value of its own.
	path := filepath.Join(t.TempDir(), "cfg.yaml")
	if err := os.WriteFile(path, []byte("log_retention:\n  upload_logs_days: 0\n  system_logs_days: 30\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	want.UploadLogsDays, want.SystemLogsDays = 0, 30
	if cfg, err := Load(path); err != nil || cfg.LogRetention != want {
		t.Fatalf("log_retention = %+v (err %v), want %+v", cfg.LogRetention, err, want)
	}

	t.Setenv("LOG_RETENTION_UPLOAD_LOGS_DAYS", "1")
	t.Setenv("LOG_RETENTION_SYSTEM_LOGS_UPLOAD_DAYS", "2")
	t.Setenv("LOG_RETENTION_SYSTEM_LOGS_DAYS", "0")
	t.Setenv("LOG_RETENTION_RISK_EVENTS_DAYS", "4")
	t.Setenv("LOG_RETENTION_BOT_SECURITY_ALERTS_DAYS", "5")
	want = LogRetentionConfig{UploadLogsDays: 1, SystemLogsUploadDays: 2, RiskEventsDays: 4, BotSecurityAlertsDays: 5}
	if cfg, err := Load(path); err != nil || cfg.LogRetention != want {
		t.Fatalf("log_retention with environment = %+v (err %v), want %+v", cfg.LogRetention, err, want)
	}
}
