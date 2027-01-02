package architecture

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"gopkg.in/yaml.v3"
)

// The support agent has one address. It is reached without a session, so the
// rule must open nothing beside it and must pass no identity on.
func TestOathkeeperAgentRule(t *testing.T) {
	rules := loadCompiledOathkeeperRules(t)
	const rule = "haruki-public-agent-mcp"
	for path, want := range map[string]string{
		"/api/agent/mcp":                "POST",
		"/api/agent/mcp/":               "",
		"/api/agent/mcp/tools":          "",
		"/api/agent/mcp/../../admin":    "",
		"/api/agent":                    "",
		"/api/agent/":                   "",
		"/api/agent/other":              "",
		"/x/api/agent/mcp":              "",
		"/internal/api/agent/mcp":       "",
		"/api/agents/mcp":               "",
		"/api/agent/mcp%2f..%2fprivate": "",
	} {
		for _, method := range oathkeeperProbeMethods {
			got := matchingOathkeeperRules(rules, method, "https://toolbox.example.com"+path)
			switch {
			case method != want && len(got) != 0:
				t.Errorf("%s %s: matched %v", method, path, oathkeeperRuleIDs(got))
			case method == want && (len(got) != 1 || got[0].ID != rule):
				t.Errorf("%s %s: want only %q, matched %v", method, path, rule, oathkeeperRuleIDs(got))
			case method == want:
				assertBackendUpstream(t, got[0])
			}
		}
	}

	// The tokens of the agent are made, and its requests decided, where a session
	// is needed.
	for _, path := range []string{
		"/api/admin/agent/tokens", "/api/admin/agent/tokens/1",
		"/api/admin/agent/requests", "/api/admin/agent/requests/1/approve", "/api/admin/agent/requests/1/reject",
	} {
		for _, method := range []string{"GET", "POST", "DELETE"} {
			if got := matchingOathkeeperRules(rules, method, "https://toolbox.example.com"+path); len(got) != 1 || got[0].ID != "haruki-protected-admin" {
				t.Errorf("%s %s: matched %v", method, path, oathkeeperRuleIDs(got))
			}
		}
	}
}

// Whatever header stands for an identity behind the proxy is blanked on the way
// to the agent's entrance.
func TestOathkeeperAgentRulePassesNoIdentity(t *testing.T) {
	var config struct {
		Mutators struct {
			Header struct {
				Config struct {
					Headers map[string]string `yaml:"headers"`
				} `yaml:"config"`
			} `yaml:"header"`
		} `yaml:"mutators"`
	}
	contents, err := os.ReadFile(filepath.Join(repositoryRoot(t), "external", "oathkeeper", "oathkeeper.yml"))
	if err == nil {
		err = yaml.Unmarshal(contents, &config)
	}
	if err != nil {
		t.Fatal(err)
	}
	identity := config.Mutators.Header.Config.Headers
	rules := loadOathkeeperRules(t)
	i := slices.IndexFunc(rules, func(rule oathkeeperRule) bool { return rule.ID == "haruki-public-agent-mcp" })
	if i < 0 || len(rules[i].Mutators) != 1 || rules[i].Mutators[0].Handler != "header" {
		t.Fatal("the rule has to have one mutator, for headers")
	}
	blanked := rules[i].Mutators[0].Config.Headers
	if len(identity) == 0 {
		t.Fatal("oathkeeper.yml sets no headers")
	}
	for _, name := range slices.Sorted(maps.Keys(identity)) {
		if value, ok := blanked[name]; !ok || value != "" {
			t.Errorf("%s = %q (present %v), want it blanked", name, value, ok)
		}
	}
}
