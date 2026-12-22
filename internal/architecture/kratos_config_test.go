package architecture

import (
	json "encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	harukiAPI "github.com/Team-Haruki/Haruki-Toolbox-Backend/api"
	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"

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

// A sign-in that Kratos does not report counts as none, so every method that is
// switched on has the login hook. Without a token none of them has.
func TestKratosReportsEverySignInMethod(t *testing.T) {
	root := repositoryRoot(t)
	var config struct {
		Selfservice struct {
			Methods map[string]struct {
				Enabled bool `yaml:"enabled"`
			} `yaml:"methods"`
		} `yaml:"selfservice"`
	}
	if err := yaml.Unmarshal([]byte(readRepositoryFile(t, filepath.Join(root, "external", "kratos", "kratos.yml"))), &config); err != nil {
		t.Fatal(err)
	}
	services := loadComposeServices(t, filepath.Join(root, "docker-compose.yml"))
	kratos := services["kratos"]
	methods := map[string]bool{"CODE": true} // Always on; a setting decides what it is used for.
	for name, method := range config.Selfservice.Methods {
		if method.Enabled {
			methods[strings.ToUpper(name)] = true
		}
	}
	for name, value := range kratos.Environment {
		if method, ok := strings.CutPrefix(name, "SELFSERVICE_METHODS_"); ok && strings.HasSuffix(method, "_ENABLED") && value == "true" {
			methods[strings.TrimSuffix(method, "_ENABLED")] = true
		}
	}
	if len(methods) < 7 {
		t.Fatalf("only found the methods %v", methods)
	}

	var hook string
	for method := range methods {
		value := kratos.Environment["SELFSERVICE_FLOWS_LOGIN_AFTER_"+method]
		if hook == "" {
			hook = value
		}
		if value == "" || value != hook {
			t.Errorf("the login hook of %s is %q, that of another method %q", method, value, hook)
		}
	}
	inner, ok := strings.CutPrefix(hook, "{${IDP_LOGIN_HOOK_TOKEN:+")
	inner, closed := strings.CutSuffix(inner, "}}")
	if !ok || !closed {
		t.Fatalf("the login hook does not depend on IDP_LOGIN_HOOK_TOKEN alone: %q", hook)
	}
	var after struct {
		Hooks []struct {
			Hook   string `json:"hook"`
			Config struct {
				URL    string `json:"url"`
				Method string `json:"method"`
				Body   string `json:"body"`
				Auth   struct {
					Type   string            `json:"type"`
					Config map[string]string `json:"config"`
				} `json:"auth"`
				Response map[string]any `json:"response"`
			} `json:"config"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal([]byte("{"+strings.ReplaceAll(inner, "${IDP_LOGIN_HOOK_TOKEN}", "a-token")+"}"), &after, json.RejectUnknownMembers(true)); err != nil || len(after.Hooks) != 1 {
		t.Fatalf("login hook: %v: %s", err, inner)
	}
	report := after.Hooks[0].Config
	if want := "http://identity-ingress:4480" + harukiAPI.IdentityRoutePrefix + oauth2Module.LoginHookPath; report.URL != want || report.Method != "POST" {
		t.Errorf("the login hook calls %s %s, want %s", report.Method, report.URL, want)
	}
	if auth := report.Auth; auth.Type != "api_key" || auth.Config["in"] != "header" || auth.Config["name"] != "Authorization" || auth.Config["value"] != "Bearer a-token" {
		t.Errorf("the login hook authenticates with %+v", auth)
	}
	// response.ignore would let a sign-in through that was not recorded.
	if len(report.Response) != 0 {
		t.Errorf("the answer of the login hook is treated specially: %v", report.Response)
	}
	if !slices.Contains(kratos.Volumes, "${STACK_HOST_ROOT}/kratos/hooks:/etc/config/kratos/hooks:ro") {
		t.Errorf("the hooks are not mounted: %v", kratos.Volumes)
	}
	file, ok := strings.CutPrefix(report.Body, "file:///etc/config/kratos/")
	if _, err := os.Stat(filepath.Join(root, "external", "kratos", file)); !ok || err != nil {
		t.Errorf("the body of the login hook %q: %v", report.Body, err)
	}

	assertComposeEnv(t, "backend", services["backend"].Environment, map[string]string{
		"IDP_DB_URL":                 "${IDP_DB_URL:-}",
		"IDP_LOGIN_HOOK_TOKEN":       "${IDP_LOGIN_HOOK_TOKEN:-}",
		"KRATOS_BROWSER_URL":         "${KRATOS_PUBLIC_BASE_URL}",
		"OAUTH2_LOGIN_TRANSACTIONS":  "${OAUTH2_LOGIN_TRANSACTIONS:-false}",
		"OAUTH2_FIRST_PARTY_CLIENTS": "${OAUTH2_FIRST_PARTY_CLIENTS:-}",
		"OAUTH2_LINKED_LOGOUT":       "${OAUTH2_LINKED_LOGOUT:-false}",
	})
	assertFileContainsAll(t, filepath.Join(root, ".env.example"), "\nIDP_DB_URL=\n", "\nIDP_LOGIN_HOOK_TOKEN=\n", "\nOAUTH2_LOGIN_TRANSACTIONS=false\n",
		"\nOAUTH2_FIRST_PARTY_CLIENTS=\n", "\nOAUTH2_LINKED_LOGOUT=false\n")
}
