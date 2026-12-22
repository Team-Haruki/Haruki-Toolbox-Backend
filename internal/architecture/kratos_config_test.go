package architecture

import (
	"os"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// A changed or recovered password must not leave the sessions of whoever knew
// the old one.
func TestKratosSignsOutOtherDevicesAfterAPasswordChange(t *testing.T) {
	raw, err := os.ReadFile("../../external/kratos/kratos.yml")
	if err != nil {
		t.Fatal(err)
	}
	type hook struct {
		Hook string `yaml:"hook"`
	}
	type hooks []hook
	var config struct {
		Selfservice struct {
			Flows struct {
				Settings struct {
					After struct {
						Password struct {
							Hooks hooks `yaml:"hooks"`
						} `yaml:"password"`
					} `yaml:"after"`
				} `yaml:"settings"`
				Recovery struct {
					After struct {
						Hooks hooks `yaml:"hooks"`
					} `yaml:"after"`
				} `yaml:"recovery"`
			} `yaml:"flows"`
		} `yaml:"selfservice"`
	}
	if err := yaml.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	flows := config.Selfservice.Flows
	for name, list := range map[string]hooks{"settings.after.password": flows.Settings.After.Password.Hooks, "recovery.after": flows.Recovery.After.Hooks} {
		if !slices.Contains(list, hook{"revoke_active_sessions"}) {
			t.Errorf("selfservice.flows.%s does not revoke the other sessions", name)
		}
	}
}
