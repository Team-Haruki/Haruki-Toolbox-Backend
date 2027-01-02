package tickettriage

import (
	"errors"
	"fmt"
	"io"
	"maps"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	json "encoding/json/v2"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
)

const (
	minTimeoutSeconds = 2
	// maxTimeoutSeconds keeps one ticket from holding up those behind it until
	// they are too old.
	maxTimeoutSeconds = 120
	maxModelName      = 128
	maxKeyFileBytes   = 4096
)

// Config is a checked ticket_triage section. The zero value is a switched off
// one.
type Config struct {
	baseURL string
	// apiKey is a pointer so that printing a Config does not print the key.
	apiKey     *string
	model      string
	jsonObject bool
	// parameters are JSON, and none of them is a field that the client sets.
	parameters map[string]any
	timeout    time.Duration
	daily      int
	perUser    int
}

// Enabled reports whether tickets can be judged at all.
func (c Config) Enabled() bool { return c.apiKey != nil }

// ParseConfig checks the settings and reads the API key, if they are switched on.
// No error contains the key.
func ParseConfig(settings harukiConfig.TicketTriageConfig) (Config, error) {
	if !settings.Enabled {
		return Config{}, nil
	}
	baseURL := strings.TrimRight(strings.TrimSpace(settings.BaseURL), "/")
	parsed, err := url.Parse(baseURL)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return Config{}, errors.New("ticket_triage.base_url must be an https URL without user info, query and fragment")
	}
	model := strings.TrimSpace(settings.Model)
	if model == "" || len(model) > maxModelName {
		return Config{}, fmt.Errorf("ticket_triage.model is required, with at most %d characters", maxModelName)
	}
	if settings.ResponseFormat != "json_schema" && settings.ResponseFormat != "json_object" {
		return Config{}, errors.New("ticket_triage.response_format must be json_schema or json_object")
	}
	for name := range settings.Parameters {
		if slices.Contains(ownFields, name) {
			return Config{}, fmt.Errorf("ticket_triage.parameters must not contain %s", name)
		}
	}
	if _, err := json.Marshal(settings.Parameters); err != nil {
		return Config{}, errors.New("ticket_triage.parameters must be what JSON can express")
	}
	if settings.TimeoutSeconds < minTimeoutSeconds || settings.TimeoutSeconds > maxTimeoutSeconds {
		return Config{}, fmt.Errorf("ticket_triage.timeout_seconds must be between %d and %d", minTimeoutSeconds, maxTimeoutSeconds)
	}
	if settings.DailyLimit < 1 || settings.PerUserDailyLimit < 1 {
		return Config{}, errors.New("ticket_triage.daily_limit and per_user_daily_limit must be positive")
	}
	key, err := readKeyFile(settings.APIKeyFile)
	if err != nil {
		return Config{}, fmt.Errorf("ticket_triage.api_key_file: %w", err)
	}
	return Config{
		baseURL: baseURL, apiKey: &key, model: model, jsonObject: settings.ResponseFormat == "json_object",
		parameters: maps.Clone(settings.Parameters),
		timeout:    time.Duration(settings.TimeoutSeconds) * time.Second, daily: settings.DailyLimit, perUser: settings.PerUserDailyLimit,
	}, nil
}

func readKeyFile(path string) (string, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return "", errors.New("no file is set")
	}
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	content, err := io.ReadAll(io.LimitReader(file, maxKeyFileBytes+1))
	if err != nil {
		return "", err
	}
	key := strings.TrimSpace(string(content))
	switch {
	case key == "":
		return "", errors.New("the file is empty")
	case len(content) > maxKeyFileBytes || strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r > '~' }):
		return "", errors.New("the file must hold the key and nothing else")
	case harukiConfig.IsExampleCredential(key):
		return "", errors.New("the file holds a placeholder")
	}
	return key, nil
}
