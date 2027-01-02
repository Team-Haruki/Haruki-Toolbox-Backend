package bootstrap

import (
	"strings"
	"testing"
)

// Switching the support agent on without naming anybody is a mistake, and must
// not look as if it were on.
func TestBuildRefusesAnAgentForNobodyBeforeAcquiringResources(t *testing.T) {
	cfg := validDeviceFlowTestConfig(t)
	cfg.OAuth2.DeviceFlow.Enabled = false
	cfg.UserSystem.KratosPublicURL = "http://kratos:4433"
	cfg.UserSystem.KratosAdminURL = "http://kratos:4434"
	cfg.GameData.URL = "postgres://unused"
	cfg.AdminAgent.Enabled = true
	if _, err := Build(cfg); err == nil || !strings.Contains(err.Error(), "admin_agent.allowed_user_ids") {
		t.Fatalf("Build err = %v, want the admin agent validation error", err)
	}
}
