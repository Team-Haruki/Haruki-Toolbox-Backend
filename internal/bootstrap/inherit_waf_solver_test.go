package bootstrap

import (
	"testing"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
)

func TestValidateInheritWAFSolverConfig(t *testing.T) {
	base := harukiConfig.Config{
		InheritWAFSolverURL:      "http://solver.internal:18080",
		InheritWAFSolverKey:      "a-private-test-key",
		InheritCaptchaServiceURL: "ws://captcha.internal:8900",
	}
	if err := validateInheritWAFSolverConfig(base); err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string]func(*harukiConfig.Config){
		"missing key":      func(c *harukiConfig.Config) { c.InheritWAFSolverKey = "" },
		"missing fallback": func(c *harukiConfig.Config) { c.InheritCaptchaServiceURL = "" },
		"bad origin":       func(c *harukiConfig.Config) { c.InheritWAFSolverURL = "http://solver.internal/other" },
	} {
		t.Run(name, func(t *testing.T) {
			cfg := base
			change(&cfg)
			if err := validateInheritWAFSolverConfig(cfg); err == nil {
				t.Fatal("invalid solver configuration accepted")
			}
		})
	}
}
