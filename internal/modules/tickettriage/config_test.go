package tickettriage

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
)

const testKey = "key-0123456789abcdef"

func keyFile(t testing.TB, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseConfig(t *testing.T) {
	// Switched off, nothing is looked at.
	if cfg, err := ParseConfig(harukiConfig.TicketTriageConfig{BaseURL: "ftp://", APIKeyFile: "/nowhere"}); err != nil || cfg.Enabled() {
		t.Errorf("switched off: %v, %v", cfg.Enabled(), err)
	}
	if New(Config{}, nil, nil, nil, nil) != nil {
		t.Error("a switched off configuration made a service")
	}

	valid := harukiConfig.DefaultTicketTriage()
	valid.Enabled, valid.BaseURL, valid.Model, valid.APIKeyFile = true, " https://model.example.test/v1/ ", "a/model", keyFile(t, testKey+"\n")
	cfg, err := ParseConfig(valid)
	if err != nil || !cfg.Enabled() || *cfg.apiKey != testKey || cfg.baseURL != "https://model.example.test/v1" || cfg.model != "a/model" ||
		cfg.jsonObject || cfg.timeout != 30*time.Second || cfg.daily != 100 || cfg.perUser != 5 {
		t.Fatalf("ParseConfig = %+v, %v", cfg, err)
	}
	for _, format := range []string{"%v", "%+v", "%#v", "%s"} {
		if printed := fmt.Sprintf(format, cfg) + fmt.Sprintf(format, newModel(cfg)); strings.Contains(printed, testKey) {
			t.Errorf("%s prints the key", format)
		}
	}

	for name, change := range map[string]func(*harukiConfig.TicketTriageConfig){
		"no address":           func(c *harukiConfig.TicketTriageConfig) { c.BaseURL = "" },
		"http":                 func(c *harukiConfig.TicketTriageConfig) { c.BaseURL = "http://model.example.test/v1" },
		"no host":              func(c *harukiConfig.TicketTriageConfig) { c.BaseURL = "https:///v1" },
		"user info":            func(c *harukiConfig.TicketTriageConfig) { c.BaseURL = "https://a:" + testKey + "@model.example.test" },
		"query":                func(c *harukiConfig.TicketTriageConfig) { c.BaseURL = "https://model.example.test/v1?key=" + testKey },
		"fragment":             func(c *harukiConfig.TicketTriageConfig) { c.BaseURL = "https://model.example.test/v1#a" },
		"no URL":               func(c *harukiConfig.TicketTriageConfig) { c.BaseURL = "https://a b" + testKey },
		"no model":             func(c *harukiConfig.TicketTriageConfig) { c.Model = " " },
		"long model":           func(c *harukiConfig.TicketTriageConfig) { c.Model = strings.Repeat("a", 129) },
		"format":               func(c *harukiConfig.TicketTriageConfig) { c.ResponseFormat = "text" },
		"own field":            func(c *harukiConfig.TicketTriageConfig) { c.Parameters = map[string]any{"messages": testKey} },
		"no JSON":              func(c *harukiConfig.TicketTriageConfig) { c.Parameters = map[string]any{"a": math.NaN()} },
		"no time":              func(c *harukiConfig.TicketTriageConfig) { c.TimeoutSeconds = 0 },
		"too much time":        func(c *harukiConfig.TicketTriageConfig) { c.TimeoutSeconds = 121 },
		"no daily limit":       func(c *harukiConfig.TicketTriageConfig) { c.DailyLimit = 0 },
		"negative user limit":  func(c *harukiConfig.TicketTriageConfig) { c.PerUserDailyLimit = -1 },
		"no key file":          func(c *harukiConfig.TicketTriageConfig) { c.APIKeyFile = "" },
		"key file not there":   func(c *harukiConfig.TicketTriageConfig) { c.APIKeyFile += ".other" },
		"key file a directory": func(c *harukiConfig.TicketTriageConfig) { c.APIKeyFile = filepath.Dir(c.APIKeyFile) },
		"empty key":            func(c *harukiConfig.TicketTriageConfig) { c.APIKeyFile = keyFile(t, " \n") },
		"two keys":             func(c *harukiConfig.TicketTriageConfig) { c.APIKeyFile = keyFile(t, testKey+"\n"+testKey) },
		"key with a line end inside": func(c *harukiConfig.TicketTriageConfig) {
			c.APIKeyFile = keyFile(t, testKey+"\r\nX-Other: a")
		},
		"key outside ASCII": func(c *harukiConfig.TicketTriageConfig) { c.APIKeyFile = keyFile(t, testKey+"é") },
		"huge key":          func(c *harukiConfig.TicketTriageConfig) { c.APIKeyFile = keyFile(t, strings.Repeat(testKey, 1000)) },
		"placeholder":       func(c *harukiConfig.TicketTriageConfig) { c.APIKeyFile = keyFile(t, "change-me-key") },
	} {
		settings := valid
		change(&settings)
		cfg, err := ParseConfig(settings)
		if err == nil || cfg.Enabled() {
			t.Errorf("%s was accepted", name)
		} else if strings.Contains(err.Error(), testKey) || !strings.Contains(err.Error(), "ticket_triage.") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
