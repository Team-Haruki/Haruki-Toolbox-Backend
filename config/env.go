package config

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"

	json "encoding/json/v2"
)

var envPlaceholderPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)

func expandEnvPreservingUnknown(content string) string {
	return envPlaceholderPattern.ReplaceAllStringFunc(content, func(token string) string {
		key := strings.TrimPrefix(token, "$")
		key = strings.TrimPrefix(key, "{")
		key = strings.TrimSuffix(key, "}")
		if value, ok := os.LookupEnv(key); ok {
			return value
		}
		return token
	})
}

func applyEnvOverrides(cfg *Config) error {
	overrideString(&cfg.Proxy, "PROXY_URL", "PROXY")
	overrideString(&cfg.InheritWAFSolverURL, "INHERIT_WAF_SOLVER_URL")
	overrideString(&cfg.InheritWAFSolverKey, "INHERIT_WAF_SOLVER_KEY")

	overrideString(&cfg.MongoDB.PrivateApiSecret, "PRIVATE_API_SECRET")
	overrideString(&cfg.MongoDB.PrivateApiUserAgent, "PRIVATE_API_USER_AGENT")

	overrideString(&cfg.GameData.URL, "GAME_DATA_URL")
	overrideString((*string)(&cfg.GameData.ReadSource), "GAME_DATA_READ_SOURCE")
	if err := overrideInt(&cfg.GameData.MaxConns, "GAME_DATA_MAX_CONNS"); err != nil {
		return err
	}
	if err := overrideInt(&cfg.GameData.MinConns, "GAME_DATA_MIN_CONNS"); err != nil {
		return err
	}

	for key, target := range map[string]*int{
		"UPLOAD_MAX_BODY_MIB":       &cfg.UploadLimits.MaxBodyMiB,
		"UPLOAD_MAX_DECODED_VALUES": &cfg.UploadLimits.MaxDecodedValues,
		"UPLOAD_MAX_DECODED_MAPS":   &cfg.UploadLimits.MaxDecodedMaps,
		"UPLOAD_MAX_RESTORED_ROWS":  &cfg.UploadLimits.MaxRestoredRows,

		"UPLOAD_MAX_COMPACT_COLUMNS": &cfg.UploadLimits.MaxCompactColumns,
		"UPLOAD_LARGE_DOCUMENTS_MIB": &cfg.UploadLimits.LargeDocumentsMiB,

		"LOG_RETENTION_UPLOAD_LOGS_DAYS":         &cfg.LogRetention.UploadLogsDays,
		"LOG_RETENTION_SYSTEM_LOGS_UPLOAD_DAYS":  &cfg.LogRetention.SystemLogsUploadDays,
		"LOG_RETENTION_SYSTEM_LOGS_DAYS":         &cfg.LogRetention.SystemLogsDays,
		"LOG_RETENTION_RISK_EVENTS_DAYS":         &cfg.LogRetention.RiskEventsDays,
		"LOG_RETENTION_BOT_SECURITY_ALERTS_DAYS": &cfg.LogRetention.BotSecurityAlertsDays,

		"TICKET_TRIAGE_TIMEOUT_SECONDS":      &cfg.TicketTriage.TimeoutSeconds,
		"TICKET_TRIAGE_DAILY_LIMIT":          &cfg.TicketTriage.DailyLimit,
		"TICKET_TRIAGE_PER_USER_DAILY_LIMIT": &cfg.TicketTriage.PerUserDailyLimit,
	} {
		if err := overrideInt(target, key); err != nil {
			return err
		}
	}

	if err := overrideBool(&cfg.TicketTriage.Enabled, "TICKET_TRIAGE_ENABLED"); err != nil {
		return err
	}
	overrideString(&cfg.TicketTriage.BaseURL, "TICKET_TRIAGE_BASE_URL")
	overrideString(&cfg.TicketTriage.Model, "TICKET_TRIAGE_MODEL")
	overrideString(&cfg.TicketTriage.APIKeyFile, "TICKET_TRIAGE_API_KEY_FILE")
	overrideString(&cfg.TicketTriage.ResponseFormat, "TICKET_TRIAGE_RESPONSE_FORMAT")
	if err := overrideJSONObject(&cfg.TicketTriage.Parameters, "TICKET_TRIAGE_PARAMETERS"); err != nil {
		return err
	}

	overrideString(&cfg.Redis.Host, "REDIS_HOST")
	if err := overrideInt(&cfg.Redis.Port, "REDIS_PORT"); err != nil {
		return err
	}
	overrideString(&cfg.Redis.Password, "REDIS_PASSWORD")

	if err := overrideBool(&cfg.Webhook.Enabled, "WEBHOOK_ENABLED"); err != nil {
		return err
	}

	overrideString(&cfg.SponsorFrames.Directory, "SPONSOR_FRAMES_DIRECTORY")
	overrideString(&cfg.SponsorFrames.PublicURL, "SPONSOR_FRAMES_PUBLIC_URL")
	overrideString(&cfg.StaticImages.Directory, "STATIC_IMAGES_DIRECTORY")

	overrideString(&cfg.Afdian.UserID, "AFDIAN_USER_ID")
	overrideString(&cfg.Afdian.OAuthClientID, "AFDIAN_OAUTH_CLIENT_ID")
	overrideString(&cfg.Afdian.OAuthClientSecret, "AFDIAN_OAUTH_CLIENT_SECRET")
	overrideString(&cfg.Afdian.OAuthRedirectURI, "AFDIAN_OAUTH_REDIRECT_URI")
	overrideString(&cfg.Afdian.APIToken, "AFDIAN_API_TOKEN", "AFDIAN_API_KEY")
	overrideString(&cfg.Afdian.APIBaseURL, "AFDIAN_API_BASE_URL")
	overrideString(&cfg.Afdian.WebhookSecret, "AFDIAN_WEBHOOK_SECRET")
	if err := overrideInt(&cfg.Afdian.RequestTimeoutSecond, "AFDIAN_REQUEST_TIMEOUT_SECONDS"); err != nil {
		return err
	}
	if err := overrideBool(&cfg.Afdian.SyncEnabled, "AFDIAN_SYNC_ENABLED"); err != nil {
		return err
	}
	if err := overrideInt(&cfg.Afdian.SyncIntervalSeconds, "AFDIAN_SYNC_INTERVAL_SECONDS"); err != nil {
		return err
	}

	overrideString(&cfg.UserSystem.DBType, "HARUKI_DB_TYPE")
	overrideString(&cfg.UserSystem.DBURL, "HARUKI_DB_URL")
	overrideString(&cfg.UserSystem.CloudflareSecret, "CLOUDFLARE_SECRET")
	if err := overrideBool(&cfg.UserSystem.TurnstileBypass, "TURNSTILE_BYPASS"); err != nil {
		return err
	}
	overrideString(&cfg.UserSystem.SMTP.SMTPAddr, "SMTP_ADDR")
	if err := overrideInt(&cfg.UserSystem.SMTP.SMTPPort, "SMTP_PORT"); err != nil {
		return err
	}
	overrideString(&cfg.UserSystem.SMTP.SMTPMail, "SMTP_MAIL")
	overrideString(&cfg.UserSystem.SMTP.SMTPPass, "SMTP_PASS")
	overrideString(&cfg.UserSystem.SMTP.MailName, "SMTP_FROM_NAME")
	if err := overrideInt(&cfg.UserSystem.SMTP.TimeoutSeconds, "SMTP_TIMEOUT_SECONDS"); err != nil {
		return err
	}
	if err := applySMTPConnectionURIFallback(cfg); err != nil {
		return err
	}
	overrideString(&cfg.UserSystem.SessionSignToken, "SESSION_SIGN_TOKEN")
	overrideString(&cfg.UserSystem.AuthProvider, "AUTH_PROVIDER")
	if err := overrideBool(&cfg.UserSystem.AuthProxyEnabled, "AUTH_PROXY_ENABLED"); err != nil {
		return err
	}
	overrideString(&cfg.UserSystem.AuthProxyTrustedHeader, "AUTH_PROXY_TRUSTED_HEADER")
	overrideString(&cfg.UserSystem.AuthProxyTrustedValue, "AUTH_PROXY_TRUSTED_VALUE", "OATHKEEPER_SHARED_SECRET")
	// Compose passes this optional variable through as ${...:-}. An empty one must
	// not drop the value from the YAML: the proxy would be locked out until it
	// sends the new secret.
	overrideNonEmptyString(&cfg.UserSystem.AuthProxyPreviousTrustedValue, "AUTH_PROXY_PREVIOUS_TRUSTED_VALUE", "OATHKEEPER_PREVIOUS_SHARED_SECRET")
	overrideString(&cfg.UserSystem.AuthProxySubjectHeader, "AUTH_PROXY_SUBJECT_HEADER")
	overrideString(&cfg.UserSystem.AuthProxyNameHeader, "AUTH_PROXY_NAME_HEADER")
	overrideString(&cfg.UserSystem.AuthProxyEmailHeader, "AUTH_PROXY_EMAIL_HEADER")
	overrideString(&cfg.UserSystem.AuthProxyEmailVerifiedHeader, "AUTH_PROXY_EMAIL_VERIFIED_HEADER")
	overrideString(&cfg.UserSystem.AuthProxyUserIDHeader, "AUTH_PROXY_USER_ID_HEADER")
	overrideString(&cfg.UserSystem.AuthProxySessionHeader, "AUTH_PROXY_SESSION_HEADER")
	overrideString(&cfg.UserSystem.KratosPublicURL, "KRATOS_PUBLIC_URL", "KRATOS_PUBLIC_BASE_URL")
	overrideString(&cfg.UserSystem.KratosAdminURL, "KRATOS_ADMIN_URL", "KRATOS_ADMIN_BASE_URL")
	if err := overrideInt(&cfg.UserSystem.KratosRequestTimeout, "KRATOS_REQUEST_TIMEOUT_SECONDS"); err != nil {
		return err
	}
	overrideString(&cfg.UserSystem.KratosSessionHeader, "KRATOS_SESSION_HEADER")
	overrideString(&cfg.UserSystem.KratosSessionCookie, "KRATOS_SESSION_COOKIE")
	overrideString(&cfg.UserSystem.KratosRecoveryTokenSHA256, "KRATOS_RECOVERY_HOOK_TOKEN_SHA256")
	if err := overrideBool(&cfg.UserSystem.KratosAutoLinkByEmail, "KRATOS_AUTO_LINK_BY_EMAIL"); err != nil {
		return err
	}
	if err := overrideBool(&cfg.UserSystem.KratosAutoProvisionUser, "KRATOS_AUTO_PROVISION_USER"); err != nil {
		return err
	}
	overrideString(&cfg.UserSystem.AvatarSaveDir, "AVATAR_SAVE_DIR", "AVATAR_STORAGE_PATH")
	overrideString(&cfg.UserSystem.AvatarURL, "AVATAR_URL", "ASSET_PUBLIC_BASE_URL")
	overrideString(&cfg.UserSystem.FrontendURL, "FRONTEND_URL", "FRONTEND_PUBLIC_URL")
	if err := overrideCSV(&cfg.UserSystem.TrustedBrowserOrigins, "TRUSTED_BROWSER_ORIGINS"); err != nil {
		return err
	}
	overrideString(&cfg.UserSystem.SocialPlatformVerifyToken, "SOCIAL_PLATFORM_VERIFY_TOKEN")

	overrideString(&cfg.Backend.Host, "BACKEND_HOST")
	if err := overrideInt(&cfg.Backend.Port, "BACKEND_PORT"); err != nil {
		return err
	}
	if err := overrideBool(&cfg.Backend.SSL, "BACKEND_SSL"); err != nil {
		return err
	}
	overrideString(&cfg.Backend.SSLCert, "BACKEND_SSL_CERT")
	overrideString(&cfg.Backend.SSLKey, "BACKEND_SSL_KEY")
	if err := overrideBool(&cfg.Backend.AutoMigrate, "BACKEND_AUTO_MIGRATE"); err != nil {
		return err
	}
	if err := overrideInt(&cfg.Backend.ShutdownTimeout, "BACKEND_SHUTDOWN_TIMEOUT_SECONDS"); err != nil {
		return err
	}
	if err := overrideInt(&cfg.Backend.TransferDrainTimeout, "BACKEND_TRANSFER_DRAIN_TIMEOUT_SECONDS"); err != nil {
		return err
	}
	overrideString(&cfg.Backend.LogLevel, "BACKEND_LOG_LEVEL")
	overrideString(&cfg.Backend.MainLogFile, "BACKEND_MAIN_LOG_FILE")
	overrideString(&cfg.Backend.AccessLog, "BACKEND_ACCESS_LOG")
	overrideString(&cfg.Backend.AccessLogPath, "BACKEND_ACCESS_LOG_PATH")
	if err := overrideCSV(&cfg.Backend.CSPConnectSrc, "BACKEND_CSP_CONNECT_SRC"); err != nil {
		return err
	}
	if err := overrideBool(&cfg.Backend.EnableTrustProxy, "BACKEND_ENABLE_TRUST_PROXY"); err != nil {
		return err
	}
	if err := overrideCSV(&cfg.Backend.TrustProxies, "BACKEND_TRUSTED_PROXIES"); err != nil {
		return err
	}
	overrideString(&cfg.Backend.ProxyHeader, "BACKEND_PROXY_HEADER")
	overrideString(&cfg.Backend.BackendURL, "BACKEND_URL", "BACKEND_PUBLIC_BASE_URL")
	overrideString(&cfg.Backend.BackendCDNURL, "BACKEND_CDN_URL")
	if err := overrideBool(&cfg.Backend.ProfilingEnabled, "BACKEND_PROFILING_ENABLED"); err != nil {
		return err
	}
	if err := overrideInt(&cfg.Backend.ProfilingIntervalSeconds, "BACKEND_PROFILING_INTERVAL_SECONDS"); err != nil {
		return err
	}
	if err := overrideInt(&cfg.Backend.DiagnosticsPort, "BACKEND_DIAGNOSTICS_PORT"); err != nil {
		return err
	}

	overrideString(&cfg.OAuth2.Provider, "OAUTH2_PROVIDER")
	overrideString(&cfg.OAuth2.HydraPublicURL, "HYDRA_PUBLIC_URL", "HYDRA_PUBLIC_BASE_URL")
	overrideString(&cfg.OAuth2.HydraBrowserURL, "HYDRA_BROWSER_URL", "BACKEND_PUBLIC_BASE_URL")
	overrideString(&cfg.OAuth2.HydraAdminURL, "HYDRA_ADMIN_URL", "HYDRA_ADMIN_BASE_URL")
	overrideNonEmptyString(&cfg.OAuth2.HydraGrantStoreURL, "HYDRA_GRANT_STORE_URL")
	overrideString(&cfg.OAuth2.HydraClientID, "HYDRA_CLIENT_ID")
	overrideString(&cfg.OAuth2.HydraClientSecret, "HYDRA_CLIENT_SECRET")
	if err := overrideInt(&cfg.OAuth2.HydraRequestTimeoutSecond, "HYDRA_REQUEST_TIMEOUT_SECONDS"); err != nil {
		return err
	}
	if err := overrideBool(&cfg.OAuth2.EnforceFreshLogin, "OAUTH2_ENFORCE_FRESH_LOGIN"); err != nil {
		return err
	}
	if err := overrideBool(&cfg.OAuth2.RememberLoginSession, "OAUTH2_REMEMBER_LOGIN_SESSION"); err != nil {
		return err
	}
	if err := overrideBool(&cfg.OAuth2.DeviceFlow.Enabled, "OAUTH2_DEVICE_FLOW_ENABLED"); err != nil {
		return err
	}
	if err := overrideCSV(&cfg.OAuth2.DeviceFlow.ClientAllowlist, "OAUTH2_DEVICE_FLOW_CLIENT_ALLOWLIST"); err != nil {
		return err
	}
	overrideString(&cfg.OAuth2.DeviceFlow.VerificationURL, "OAUTH2_DEVICE_FLOW_VERIFICATION_URL")
	overrideString(&cfg.OAuth2.DeviceFlow.HydraIssuerURL, "OAUTH2_DEVICE_FLOW_HYDRA_ISSUER_URL")
	if err := overrideCSV(&cfg.OAuth2.DeviceFlow.AllowedOrigins, "OAUTH2_DEVICE_FLOW_ALLOWED_ORIGINS"); err != nil {
		return err
	}
	overrideString(&cfg.OAuth2.DeviceFlow.UserCodeCharset, "OAUTH2_DEVICE_FLOW_USER_CODE_CHARSET")
	if err := overrideInt(&cfg.OAuth2.DeviceFlow.UserCodeLength, "OAUTH2_DEVICE_FLOW_USER_CODE_LENGTH"); err != nil {
		return err
	}
	// Parsed by startup validation, so a bad value only matters when enabled.
	overrideString(&cfg.OAuth2.DeviceFlow.UserCodeTTL, "OAUTH2_DEVICE_FLOW_USER_CODE_TTL")
	// Checked by startup validation (64 hex characters when non-empty).
	overrideString(&cfg.OAuth2.InternalAPI.TokenSHA256, "OAUTH2_INTERNAL_API_TOKEN_SHA256")
	overrideString(&cfg.OAuth2.InternalAPI.ClientID, "OAUTH2_INTERNAL_API_CLIENT_ID")
	if err := overrideCSV(&cfg.OAuth2.InternalAPI.Audience, "OAUTH2_INTERNAL_API_AUDIENCE"); err != nil {
		return err
	}

	if err := overrideInt(&cfg.SekaiClient.InheritPacing.AfterInheritCheckMS, "SEKAI_INHERIT_PAUSE_AFTER_CHECK_MS"); err != nil {
		return err
	}
	if err := overrideInt(&cfg.SekaiClient.InheritPacing.BeforeLoginMS, "SEKAI_INHERIT_PAUSE_BEFORE_LOGIN_MS"); err != nil {
		return err
	}
	if err := overrideInt(&cfg.SekaiClient.InheritPacing.SuiteFollowupMS, "SEKAI_INHERIT_PAUSE_SUITE_FOLLOWUP_MS"); err != nil {
		return err
	}
	overrideString(&cfg.InheritVault.MasterKeyFile, "INHERIT_VAULT_MASTER_KEY_FILE")
	if err := overrideInt(&cfg.InheritVault.MasterKeyVersion, "INHERIT_VAULT_MASTER_KEY_VERSION"); err != nil {
		return err
	}

	overrideString(&cfg.SekaiAPI.APIEndpoint, "SEKAI_API_ENDPOINT")
	overrideString(&cfg.SekaiAPI.APIToken, "SEKAI_API_TOKEN")
	// Compose passes this optional variable through as ${...:-}, so an unset
	// deployment variable arrives empty; only a non-empty value may replace
	// sekai_api.backup_endpoint from the YAML.
	overrideNonEmptyString(&cfg.SekaiAPI.BackupEndpoint, "SEKAI_API_BACKUP_ENDPOINT")

	// Both spellings are accepted; ALLOWED_KEYS wins when both are set.
	if err := overrideCSV(&cfg.Others.AllowedKeys, "PUBLIC_API_ALLOWED_KEYS"); err != nil {
		return err
	}
	if err := overrideCSV(&cfg.Others.AllowedKeys, "ALLOWED_KEYS"); err != nil {
		return err
	}

	overrideString(&cfg.HarukiBot.DBURL, "HARUKI_BOT_DB_URL")
	if err := overrideBool(&cfg.HarukiBot.EnableRegistration, "HARUKI_BOT_ENABLE_REGISTRATION"); err != nil {
		return err
	}
	overrideString(&cfg.HarukiBot.CredentialSignToken, "HARUKI_BOT_CREDENTIAL_SIGN_TOKEN")

	// Checked by startup validation (64 hex characters when non-empty).
	overrideString(&cfg.BotSecurity.IngestTokenSHA256, "BOT_SECURITY_INGEST_TOKEN_SHA256")
	overrideString(&cfg.EventTracker.BindingCheckTokenSHA256, "EVENT_TRACKER_BINDING_CHECK_TOKEN_SHA256")
	overrideString(&cfg.InternalUpload.TokenSHA256File, "INTERNAL_UPLOAD_TOKEN_SHA256_FILE")

	if err := overrideBool(&cfg.Story.Enabled, "STORY_ENABLED"); err != nil {
		return err
	}
	if err := overrideBool(&cfg.Story.Translation.Enabled, "STORY_TRANSLATION_ENABLED"); err != nil {
		return err
	}
	overrideString(&cfg.Story.Translation.LLMBaseURL, "STORY_LLM_BASE_URL")
	overrideString(&cfg.Story.Translation.LLMAPIKey, "STORY_LLM_API_KEY")
	overrideString(&cfg.Story.Translation.LLMModel, "STORY_LLM_MODEL")

	overrideString(&cfg.Subscription.HMESInternalBaseURL, "HARUKI_HMES_INTERNAL_BASE_URL")
	overrideString(&cfg.Subscription.HMESInternalToken, "HARUKI_HMES_INTERNAL_API_TOKEN")
	overrideString(&cfg.Subscription.UserAgent, "HARUKI_SUBSCRIPTION_USER_AGENT")
	if err := overrideInt(&cfg.Subscription.RequestTimeoutSecond, "HARUKI_SUBSCRIPTION_REQUEST_TIMEOUT_SECONDS"); err != nil {
		return err
	}

	return nil
}

func overrideString(target *string, keys ...string) {
	if value, ok := firstEnvValue(keys...); ok {
		*target = value
	}
}

// overrideNonEmptyString is overrideString for variables where an empty or
// whitespace-only value means "not set" and keeps the YAML value.
func overrideNonEmptyString(target *string, keys ...string) {
	if value, ok := firstEnvValue(keys...); ok && value != "" {
		*target = value
	}
}

func overrideInt(target *int, keys ...string) error {
	value, ok := firstEnvValue(keys...)
	if !ok {
		return nil
	}
	parsed, err := strconv.Atoi(value)
	if err != nil {
		return fmt.Errorf("invalid integer env %s=%q", firstEnvKey(keys...), value)
	}
	*target = parsed
	return nil
}

func overrideBool(target *bool, keys ...string) error {
	value, ok := firstEnvValue(keys...)
	if !ok {
		return nil
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return fmt.Errorf("invalid boolean env %s=%q", firstEnvKey(keys...), value)
	}
	*target = parsed
	return nil
}

// overrideJSONObject replaces the whole object. An empty value is one without
// fields.
func overrideJSONObject(target *map[string]any, keys ...string) error {
	value, ok := firstEnvValue(keys...)
	if !ok {
		return nil
	}
	var parsed map[string]any
	if strings.TrimSpace(value) != "" {
		if err := json.Unmarshal([]byte(value), &parsed); err != nil || parsed == nil {
			return fmt.Errorf("invalid env %s: it must be a JSON object", firstEnvKey(keys...))
		}
	}
	*target = parsed
	return nil
}

func overrideCSV(target *[]string, keys ...string) error {
	value, ok := firstEnvValue(keys...)
	if !ok {
		return nil
	}
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			result = append(result, trimmed)
		}
	}
	*target = result
	return nil
}

func firstEnvValue(keys ...string) (string, bool) {
	for _, key := range keys {
		if key == "" {
			continue
		}
		if value, ok := os.LookupEnv(key); ok {
			return strings.TrimSpace(value), true
		}
	}
	return "", false
}

func firstEnvKey(keys ...string) string {
	for _, key := range keys {
		if strings.TrimSpace(key) != "" {
			return key
		}
	}
	return ""
}
