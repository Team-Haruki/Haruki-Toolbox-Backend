package architecture

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

type kratosHook struct {
	Hook string `yaml:"hook"`
}

type kratosConfig struct {
	Selfservice struct {
		Methods struct {
			Code map[string]any `yaml:"code"`
		} `yaml:"methods"`
		Flows struct {
			Settings struct {
				After struct {
					Password struct {
						Hooks []kratosHook `yaml:"hooks"`
					} `yaml:"password"`
				} `yaml:"after"`
			} `yaml:"settings"`
			Recovery struct {
				After struct {
					Hooks []kratosHook `yaml:"hooks"`
				} `yaml:"after"`
			} `yaml:"recovery"`
		} `yaml:"flows"`
	} `yaml:"selfservice"`
}

func loadKratosConfig(t *testing.T) kratosConfig {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(repositoryRoot(t), "external", "kratos", "kratos.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var config kratosConfig
	if err := yaml.Unmarshal(raw, &config); err != nil {
		t.Fatal(err)
	}
	return config
}

func loadKratosService(t *testing.T) composeService {
	t.Helper()
	service, ok := loadComposeServices(t, filepath.Join(repositoryRoot(t), "docker-compose.yml"))["kratos"]
	if !ok {
		t.Fatal("compose has no kratos service")
	}
	return service
}

// A changed or recovered password must not leave the sessions of whoever knew
// the old one.
func TestKratosSignsOutOtherDevicesAfterAPasswordChange(t *testing.T) {
	flows := loadKratosConfig(t).Selfservice.Flows
	for name, list := range map[string][]kratosHook{"settings.after.password": flows.Settings.After.Password.Hooks, "recovery.after": flows.Recovery.After.Hooks} {
		if !slices.ContainsFunc(list, func(h kratosHook) bool { return h.Hook == "revoke_active_sessions" }) {
			t.Errorf("selfservice.flows.%s does not revoke the other sessions", name)
		}
	}
}

// Kratos accepts max_submissions anywhere below methods.code and reads it only
// from config.
func TestKratosLimitsTheTriesOfACode(t *testing.T) {
	code := loadKratosConfig(t).Selfservice.Methods.Code
	config, _ := code["config"].(map[string]any)
	if tries, ok := config["max_submissions"].(int); !ok || tries < 1 || tries > 3 {
		t.Errorf("methods.code.config.max_submissions = %v, want 1 to 3", config["max_submissions"])
	}
	if _, ok := code["max_submissions"]; ok {
		t.Error("methods.code.max_submissions has no effect")
	}
	variables := loadKratosService(t).Environment
	if got := variables["SELFSERVICE_METHODS_CODE_CONFIG_MAX_SUBMISSIONS"]; got != "${KRATOS_CODE_MAX_SUBMISSIONS:-3}" {
		t.Errorf("SELFSERVICE_METHODS_CODE_CONFIG_MAX_SUBMISSIONS = %q", got)
	}
	if _, ok := variables["SELFSERVICE_METHODS_CODE_MAX_SUBMISSIONS"]; ok {
		t.Error("SELFSERVICE_METHODS_CODE_MAX_SUBMISSIONS has no effect")
	}
}
