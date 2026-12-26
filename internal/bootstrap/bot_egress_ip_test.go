package bootstrap

import (
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
)

func TestBotEgressIPIsAPublicIPv4Address(t *testing.T) {
	for raw, valid := range map[string]bool{
		"": true, "8.8.8.8": true, "10.0.0.1": false, "127.0.0.1": false, "0.0.0.0": false,
		"8.8.8.0/24": false, "2001:db8::1": false, "example.com": false,
	} {
		var cfg harukiConfig.Config
		cfg.HarukiBot.EgressIP = raw
		if err := validateBotEgressIP(cfg); (err == nil) != valid {
			t.Errorf("%q: %v", raw, err)
		}
	}
}
