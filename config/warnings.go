package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// unknownKeyPattern matches what yaml.v3 reports for a key without a field.
var unknownKeyPattern = regexp.MustCompile(`^line (\d+): field (.*) not found in type `)

// unknownKeyWarnings lists the keys of a configuration file that no setting has.
// It reads the file as it was written, without the values of its placeholders:
// their text must not be taken for keys.
func unknownKeyWarnings(content string) []string {
	decoder := yaml.NewDecoder(strings.NewReader(envPlaceholderPattern.ReplaceAllString(content, "x")))
	decoder.KnownFields(true)
	var problems *yaml.TypeError
	if err := decoder.Decode(&Config{}); !errors.As(err, &problems) {
		return nil
	}
	var warnings []string
	for _, problem := range problems.Errors {
		// The others are about placeholders where a number belongs. They quote
		// the value, and a real one has already stopped the start.
		if found := unknownKeyPattern.FindStringSubmatch(problem); found != nil {
			warnings = append(warnings, fmt.Sprintf("unknown key %q in line %s of the configuration file is ignored", found[2], found[1]))
		}
	}
	return warnings
}

// unusedSecretWarnings names the secrets that live in the runtime configuration.
// It never takes them from the start values, so changing them there changes
// nothing.
func unusedSecretWarnings(cfg Config) []string {
	var warnings []string
	for _, secret := range []struct{ value, setting, name string }{
		{strings.TrimPrefix(strings.TrimSpace(cfg.MongoDB.PrivateApiSecret), "Bearer"), "PRIVATE_API_SECRET (mongodb.private_api_secret)", "private API token"},
		{cfg.Webhook.JWTSecret, "WEBHOOK_JWT_SECRET (webhook.jwt_secret)", "webhook JWT secret"},
	} {
		if strings.TrimSpace(secret.value) != "" {
			warnings = append(warnings, fmt.Sprintf("%s has no effect; change the %s in the runtime configuration on the administration page", secret.setting, secret.name))
		}
	}
	return warnings
}
