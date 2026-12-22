// Package botsecurity collects the bot security alerts Haruki Cloud raises
// (a bot or source crossing a failure threshold) and lets admins triage them.
// Cloud posts alerts to an internal endpoint on the backend port; admins read
// and update them under /api/admin/bot-security.
package botsecurity

import (
	platformAuthHeader "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/authheader"
)

// IngestConfig is the immutable configuration of the ingest endpoint. Its
// zero value is disabled: the route is not registered.
type IngestConfig struct {
	token platformAuthHeader.TokenHash
}

// ParseIngestConfig validates bot_security.ingest_token_sha256. An empty value
// (after trimming) disables ingestion; otherwise it must be exactly 64 hex
// characters in either case. Errors name the key but never repeat its value.
func ParseIngestConfig(tokenSHA256 string) (IngestConfig, error) {
	token, err := platformAuthHeader.ParseTokenHash("bot_security.ingest_token_sha256", tokenSHA256)
	return IngestConfig{token: token}, err
}

// Enabled reports whether ingestion is configured.
func (c IngestConfig) Enabled() bool {
	return c.token.Enabled()
}
