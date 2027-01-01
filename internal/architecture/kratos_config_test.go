package architecture

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type kratosHook struct {
	Hook   string         `yaml:"hook"`
	Config map[string]any `yaml:"config"`
}

type kratosConfig struct {
	Selfservice struct {
		Methods struct {
			Code map[string]any `yaml:"code"`
		} `yaml:"methods"`
		Flows struct {
			Settings struct {
				After map[string]struct {
					Hooks []kratosHook `yaml:"hooks"`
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
	for name, list := range map[string][]kratosHook{"settings.after.password": flows.Settings.After["password"].Hooks, "recovery.after": flows.Recovery.After.Hooks} {
		if !slices.ContainsFunc(list, func(h kratosHook) bool { return h.Hook == "revoke_active_sessions" }) {
			t.Errorf("selfservice.flows.%s does not revoke the other sessions", name)
		}
	}
}

// The backend accepts or refuses a recovery before Kratos does anything else.
func TestKratosAsksTheBackendAboutEveryRecovery(t *testing.T) {
	hooks := loadKratosConfig(t).Selfservice.Flows.Recovery.After.Hooks
	if len(hooks) != 2 || hooks[0].Hook != "web_hook" || hooks[1].Hook != "revoke_active_sessions" {
		t.Fatalf("recovery.after.hooks = %v, want the web hook and then revoke_active_sessions", hooks)
	}
	fields := flattenKratosHooks(hooks)
	if fields["0_CONFIG_URL"] != "http://backend:16666/internal/kratos/recovery" || fields["0_CONFIG_METHOD"] != "POST" {
		t.Errorf("the hook goes to %s %s", fields["0_CONFIG_METHOD"], fields["0_CONFIG_URL"])
	}
	// Without parse a refusal has no message; with ignore it is none.
	if fields["0_CONFIG_RESPONSE_PARSE"] != "true" || (fields["0_CONFIG_RESPONSE_IGNORE"] != "" && fields["0_CONFIG_RESPONSE_IGNORE"] != "false") {
		t.Error("Kratos does not follow the answer of the backend")
	}
	checkKratosHookVariables(t, "SELFSERVICE_FLOWS_RECOVERY_AFTER_HOOKS_", "recovery.jsonnet", 0, fields)
}

// Every method that changes how somebody signs in is told to the backend, which
// mails about it.
func TestKratosTellsTheBackendAboutEveryChangeInTheSettings(t *testing.T) {
	after := loadKratosConfig(t).Selfservice.Flows.Settings.After
	// The methods of a settings flow that Kratos has hooks for.
	methods := []string{"lookup_secret", "oidc", "passkey", "password", "profile", "totp", "webauthn"}
	if got := slices.Sorted(maps.Keys(after)); !slices.Equal(got, methods) {
		t.Fatalf("settings.after has %v, want %v", got, methods)
	}
	for _, method := range methods {
		hooks := after[method].Hooks
		position := len(hooks) - 1
		if method == "password" && (len(hooks) != 2 || hooks[0].Hook != "revoke_active_sessions") || method != "password" && len(hooks) != 1 || hooks[position].Hook != "web_hook" {
			t.Errorf("settings.after.%s.hooks = %v", method, hooks)
			continue
		}
		fields := flattenKratosHooks(hooks)
		hook := fmt.Sprint(position)
		if fields[hook+"_CONFIG_URL"] != "http://backend:16666/internal/kratos/settings/"+method || fields[hook+"_CONFIG_METHOD"] != "POST" {
			t.Errorf("the hook for %s goes to %s %s", method, fields[hook+"_CONFIG_METHOD"], fields[hook+"_CONFIG_URL"])
		}
		// Otherwise Kratos waits for the backend, and an error stops the change.
		if fields[hook+"_CONFIG_RESPONSE_IGNORE"] != "true" || fields[hook+"_CONFIG_RESPONSE_PARSE"] != "" || fields[hook+"_CONFIG_CAN_INTERRUPT"] != "" {
			t.Errorf("a change with %s waits for the backend", method)
		}
		checkKratosHookVariables(t, "SELFSERVICE_FLOWS_SETTINGS_AFTER_"+strings.ToUpper(method)+"_HOOKS_", "settings.jsonnet", position, fields)
	}
}

// checkKratosHookVariables compares the hooks in kratos.yml with the variables of
// docker-compose, and looks for the template and the token of the web hook.
func checkKratosHookVariables(t *testing.T, prefix, templateName string, webHook int, fields map[string]string) {
	t.Helper()
	config := fmt.Sprint(webHook) + "_CONFIG_"
	if !strings.HasPrefix(fields[config+"AUTH_CONFIG_VALUE"], "Bearer change-me-") {
		t.Error("kratos.yml must hold a placeholder for the token")
	}
	fields[config+"AUTH_CONFIG_VALUE"] = "Bearer ${KRATOS_RECOVERY_HOOK_TOKEN:?Set a deployment-specific KRATOS_RECOVERY_HOOK_TOKEN}"

	// Kratos merges the variables into the list entry by entry, and does not
	// start if that gives an entry two kinds. So both have to say the same.
	service := loadKratosService(t)
	variables := map[string]string{}
	for name, value := range service.Environment {
		if key, ok := strings.CutPrefix(name, prefix); ok {
			variables[key] = value
		}
	}
	if !maps.Equal(variables, fields) {
		t.Errorf("the variables %s* are\n%v\nbut kratos.yml says\n%v", prefix, variables, fields)
	}

	template := "/etc/config/kratos/" + templateName
	if fields[config+"BODY"] != "file://"+template || !slices.ContainsFunc(service.Volumes, func(volume string) bool {
		return strings.HasSuffix(volume, "/kratos/"+templateName+":"+template+":ro")
	}) {
		t.Errorf("%s is not both used (%s) and mounted", template, fields[config+"BODY"])
	}
	// Kratos goes out through a proxy, which must not get the token.
	if service.Environment["HTTP_PROXY"] != "" && !slices.Contains(strings.Split(service.Environment["NO_PROXY"], ","), "backend") {
		t.Error("NO_PROXY of kratos does not name backend")
	}
}

// flattenKratosHooks names every field as the variables do.
func flattenKratosHooks(hooks []kratosHook) map[string]string {
	fields := map[string]string{}
	for i, hook := range hooks {
		flattenKratosConfig(fields, fmt.Sprint(i), map[string]any{"hook": hook.Hook})
		flattenKratosConfig(fields, fmt.Sprint(i)+"_CONFIG", hook.Config)
	}
	return fields
}

func flattenKratosConfig(fields map[string]string, prefix string, value any) {
	if object, ok := value.(map[string]any); ok {
		for name, member := range object {
			flattenKratosConfig(fields, prefix+"_"+strings.ToUpper(name), member)
		}
		return
	}
	fields[prefix] = fmt.Sprint(value)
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

// Somebody who forgot the password has no session to show.
func TestRecoveryCanBeBegunWithoutASession(t *testing.T) {
	const address = "https://toolbox-api.example.com/api/user/reset-password/send"
	matches := 0
	for _, rule := range loadOathkeeperRules(t) {
		if !compileOathkeeperURL(t, rule.Match.URL).MatchString(address) || !slices.Contains(rule.Match.Methods, "POST") {
			continue
		}
		matches++
		if len(rule.Authenticators) != 1 || rule.Authenticators[0].Handler != "noop" {
			t.Errorf("rule %s asks for a session", rule.ID)
		}
	}
	if matches != 1 {
		t.Errorf("%d rules match POST %s, want 1", matches, address)
	}
}

// The gateway says whose address a request to verify one is about.
func TestAddressVerificationNeedsASession(t *testing.T) {
	rules := loadCompiledOathkeeperRules(t)
	const prefix = "/api/user/me/email-verification/"
	registered := 0
	for _, route := range registeredRoutes(t) {
		if !strings.HasPrefix(route.path, prefix) {
			continue
		}
		registered++
		for _, base := range oathkeeperProbeBases {
			for _, suffix := range []string{"", "/"} {
				rule := assertSingleRule(t, rules, route.method, base+route.path+suffix, "haruki-protected-user-post")
				assertBackendUpstream(t, rule)
				assertCookieSessionWithHeaders(t, rule)
			}
		}
	}
	if registered != 2 {
		t.Errorf("route manifest lists %d routes below %s, want 2", registered, prefix)
	}
}
