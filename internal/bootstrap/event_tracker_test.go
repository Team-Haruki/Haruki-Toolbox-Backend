package bootstrap

import (
	"strings"
	"testing"
)

func TestEventTrackerBindingCheckToken(t *testing.T) {
	cfg := validDeviceFlowTestConfig(t)
	if token, err := eventTrackerBindingCheckToken(cfg); err != nil || token.Enabled() {
		t.Fatalf("enabled %v err %v without a hash, want disabled", token.Enabled(), err)
	}
	cfg.EventTracker.BindingCheckTokenSHA256 = testInternalAPIHash
	if token, err := eventTrackerBindingCheckToken(cfg); err != nil || !token.Enabled() {
		t.Fatalf("enabled %v err %v with a hash, want enabled", token.Enabled(), err)
	}
}

func TestBuildRefusesInvalidBindingCheckHashBeforeAcquiringResources(t *testing.T) {
	cfg := validDeviceFlowTestConfig(t)
	cfg.OAuth2.DeviceFlow.Enabled = false
	cfg.UserSystem.KratosPublicURL = "http://kratos:4433"
	cfg.UserSystem.KratosAdminURL = "http://kratos:4434"
	cfg.GameData.URL = "postgres://unused"
	cfg.EventTracker.BindingCheckTokenSHA256 = "plain-token"
	_, err := Build(cfg)
	if err == nil || !strings.Contains(err.Error(), "event_tracker.binding_check_token_sha256") || strings.Contains(err.Error(), "plain-token") {
		t.Fatalf("Build err = %v, want an error that names the key only", err)
	}
}
