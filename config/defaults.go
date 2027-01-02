package config

import (
	"fmt"
	"strings"
)

// DefaultTransferDrainTimeoutSeconds is longer than an inherit job can take
// from the executing game call until its credential and the new transfer code
// are stored, also with PostgreSQL down (the upload package tests this).
// docker-compose.yml gives the backend a stop_grace_period above it.
const DefaultTransferDrainTimeoutSeconds = 150

// DefaultUploadLimits: see UploadLimitsConfig. 64 MiB is what the iOS chunk
// upload has always accepted in total. The counts are about seven times those
// of the largest JP suite, estimated from its size.
func DefaultUploadLimits() UploadLimitsConfig {
	return UploadLimitsConfig{
		MaxBodyMiB:       64,
		MaxDecodedValues: 10_000_000,
		MaxDecodedMaps:   1_000_000,
		MaxRestoredRows:  1_000_000,

		MaxCompactColumns: 1024,
		LargeDocumentsMiB: 512,
	}
}

// OrDefault fills in the default of every limit that is not positive.
func (c UploadLimitsConfig) OrDefault() UploadLimitsConfig {
	defaults := DefaultUploadLimits()
	for _, limit := range []struct{ value, fallback *int }{
		{&c.MaxBodyMiB, &defaults.MaxBodyMiB},
		{&c.MaxDecodedValues, &defaults.MaxDecodedValues},
		{&c.MaxDecodedMaps, &defaults.MaxDecodedMaps},
		{&c.MaxRestoredRows, &defaults.MaxRestoredRows},
		{&c.MaxCompactColumns, &defaults.MaxCompactColumns},
		{&c.LargeDocumentsMiB, &defaults.LargeDocumentsMiB},
	} {
		if *limit.value <= 0 {
			*limit.value = *limit.fallback
		}
	}
	return c
}

// DefaultLogRetention: see LogRetentionConfig.
func DefaultLogRetention() LogRetentionConfig {
	return LogRetentionConfig{
		UploadLogsDays:        180,
		SystemLogsUploadDays:  90,
		SystemLogsDays:        365,
		RiskEventsDays:        365,
		BotSecurityAlertsDays: 365,
	}
}

// DefaultTicketTriage: see TicketTriageConfig.
func DefaultTicketTriage() TicketTriageConfig {
	return TicketTriageConfig{
		ResponseFormat:    "json_schema",
		TimeoutSeconds:    30,
		DailyLimit:        100,
		PerUserDailyLimit: 5,
	}
}

func defaultConfig() Config {
	return Config{
		UploadLimits: DefaultUploadLimits(),
		LogRetention: DefaultLogRetention(),
		TicketTriage: DefaultTicketTriage(),
		Backend: BackendConfig{
			AutoMigrate:          false,
			ShutdownTimeout:      10,
			TransferDrainTimeout: DefaultTransferDrainTimeoutSeconds,
		},
		GameData: GameDataConfig{
			ReadSource: GameDataReadPostgres,
			// MaxConns 0 keeps pgx's own default; MinConns 0 is resolved to
			// MaxConns by the pool so it always starts warm.
			MaxConns: 0,
			MinConns: 0,
		},
		OAuth2: OAuth2Config{
			Provider:                  "hydra",
			HydraRequestTimeoutSecond: 10,
			DeviceFlow:                defaultOAuth2DeviceFlowConfig(),
			InternalAPI: OAuth2InternalAPIConfig{
				ClientID: DefaultOAuth2InternalAPIClientID,
				Audience: DefaultOAuth2InternalAPIAudience(),
			},
		},
		UserSystem: UserSystemConfig{
			AuthProvider:                 "kratos",
			AuthProxyTrustedHeader:       "X-Auth-Proxy-Secret",
			AuthProxySubjectHeader:       "X-Kratos-Identity-Id",
			AuthProxyNameHeader:          "X-User-Name",
			AuthProxyEmailHeader:         "X-User-Email",
			AuthProxyEmailVerifiedHeader: "X-User-Email-Verified",
			AuthProxyUserIDHeader:        "X-User-Id",
			KratosRequestTimeout:         10,
			KratosSessionHeader:          "X-Session-Token",
			KratosSessionCookie:          "ory_kratos_session",
			KratosAutoLinkByEmail:        false,
			KratosAutoProvisionUser:      true,
			SMTP: SMTPConfig{
				TimeoutSeconds: 10,
			},
		},
		Webhook: WebhookConfig{
			Enabled: true,
		},
		Afdian: AfdianConfig{
			APIBaseURL:           "https://afdian.com/api/open",
			RequestTimeoutSecond: 10,
			SyncEnabled:          true,
			SyncIntervalSeconds:  300,
		},
		Subscription: SubscriptionConfig{
			UserAgent:            "Haruki-Toolbox-Backend",
			RequestTimeoutSecond: 5,
		},
		SekaiClient: SekaiClientConfig{
			InheritPacing: DefaultSekaiInheritPacingConfig(),
		},
	}
}

// DefaultSekaiInheritPacingConfig returns the default inherit pauses.
func DefaultSekaiInheritPacingConfig() SekaiInheritPacingConfig {
	return SekaiInheritPacingConfig{
		AfterInheritCheckMS: DefaultInheritPauseAfterCheckMS,
		BeforeLoginMS:       DefaultInheritPauseBeforeLoginMS,
		SuiteFollowupMS:     DefaultInheritPauseSuiteFollowupMS,
	}
}

// Normalized returns p with every unset (0 or less) pause replaced by its
// default.
func (p SekaiInheritPacingConfig) Normalized() SekaiInheritPacingConfig {
	d := DefaultSekaiInheritPacingConfig()
	if p.AfterInheritCheckMS <= 0 {
		p.AfterInheritCheckMS = d.AfterInheritCheckMS
	}
	if p.BeforeLoginMS <= 0 {
		p.BeforeLoginMS = d.BeforeLoginMS
	}
	if p.SuiteFollowupMS <= 0 {
		p.SuiteFollowupMS = d.SuiteFollowupMS
	}
	return p
}

// defaultOAuth2DeviceFlowConfig mirrors the compose defaults of
// DEVICE_FLOW_USER_CODE_* so Hydra and the backend agree out of the box.
func defaultOAuth2DeviceFlowConfig() OAuth2DeviceFlowConfig {
	return OAuth2DeviceFlowConfig{
		Enabled:                      false,
		UserCodeCharset:              "BCDFGHJKLMNPQRSTVWXZ",
		UserCodeLength:               8,
		UserCodeTTL:                  "10m",
		MinPollIntervalSeconds:       5,
		ClaimTTLSeconds:              300,
		ApproveLeaseSeconds:          30,
		ApprovalTimeoutSeconds:       15,
		MinRemainingSecondsToApprove: 30,
		MaxApproveAttempts:           3,
		RecordGraceSeconds:           1800,
		ReaperIntervalSeconds:        60,
		ReaperGraceSeconds:           60,
		Limits: OAuth2DeviceFlowLimits{
			AuthAttemptUnknownClientWarnPer10m: 6000,
			AuthAttemptClientWarnMultiplier:    10,
			AuthIssuedGlobalPer10m:             1200,
			AuthIssuedPublicPer10m:             600,
			AuthIssuedConfidentialPer10m:       600,
			AuthIssuedClientDefaultPer10m:      60,
			LookupUserPer10m:                   30,
			LookupFailUserPer10m:               5,
			LookupFailUserPerDay:               20,
			LookupFailGlobalPer10m:             150,
			DecisionUserPerDay:                 20,
			MaxSlowDown:                        30,
			MaxIntervalSeconds:                 60,
		},
	}
}

func normalizeConfigDefaults(cfg *Config) error {
	if err := validateCryptoConfig(*cfg); err != nil {
		return err
	}
	// `public_api_allowed_keys` was renamed to `allowed_keys` when the list
	// became the single allowlist for every non-private API. Accept the old
	// spelling rather than silently serving an empty allowlist, which would turn
	// every public game-data response into {}.
	if len(cfg.Others.AllowedKeys) == 0 && len(cfg.Others.DeprecatedPublicAPIAllowedKeys) > 0 {
		cfg.Others.AllowedKeys = append([]string(nil), cfg.Others.DeprecatedPublicAPIAllowedKeys...)
	}
	cfg.Others.DeprecatedPublicAPIAllowedKeys = nil

	if cfg.GameData.ReadSource == "" {
		cfg.GameData.ReadSource = GameDataReadPostgres
	}
	switch cfg.GameData.ReadSource {
	case GameDataReadPostgres:
	default:
		return fmt.Errorf("game_data.read_source must be %q, got %q", GameDataReadPostgres, cfg.GameData.ReadSource)
	}

	if cfg.Backend.ShutdownTimeout <= 0 {
		cfg.Backend.ShutdownTimeout = 10
	}
	if cfg.Backend.TransferDrainTimeout <= 0 {
		cfg.Backend.TransferDrainTimeout = DefaultTransferDrainTimeoutSeconds
	}
	cfg.UploadLimits = cfg.UploadLimits.OrDefault()
	cfg.SekaiClient.InheritPacing = cfg.SekaiClient.InheritPacing.Normalized()
	if cfg.InheritVault.MasterKeyVersion <= 0 {
		cfg.InheritVault.MasterKeyVersion = 1
	}
	if cfg.Backend.ProfilingIntervalSeconds <= 0 {
		cfg.Backend.ProfilingIntervalSeconds = 15
	}
	if cfg.Backend.DiagnosticsPort == 0 {
		cfg.Backend.DiagnosticsPort = 6060
		if cfg.Backend.Port == 6060 {
			cfg.Backend.DiagnosticsPort = 6061
		}
	}
	if cfg.UserSystem.SMTP.TimeoutSeconds <= 0 {
		cfg.UserSystem.SMTP.TimeoutSeconds = 10
	}
	switch strings.ToLower(strings.TrimSpace(cfg.UserSystem.AuthProvider)) {
	case "", "kratos":
		cfg.UserSystem.AuthProvider = "kratos"
	default:
		return fmt.Errorf("invalid user_system.auth_provider %q", strings.TrimSpace(cfg.UserSystem.AuthProvider))
	}
	if cfg.UserSystem.KratosRequestTimeout <= 0 {
		cfg.UserSystem.KratosRequestTimeout = 10
	}
	if strings.TrimSpace(cfg.UserSystem.AuthProxyTrustedHeader) == "" {
		cfg.UserSystem.AuthProxyTrustedHeader = "X-Auth-Proxy-Secret"
	}
	if strings.TrimSpace(cfg.UserSystem.AuthProxySubjectHeader) == "" {
		cfg.UserSystem.AuthProxySubjectHeader = "X-Kratos-Identity-Id"
	}
	if strings.TrimSpace(cfg.UserSystem.AuthProxyNameHeader) == "" {
		cfg.UserSystem.AuthProxyNameHeader = "X-User-Name"
	}
	if strings.TrimSpace(cfg.UserSystem.AuthProxyEmailHeader) == "" {
		cfg.UserSystem.AuthProxyEmailHeader = "X-User-Email"
	}
	if strings.TrimSpace(cfg.UserSystem.AuthProxyEmailVerifiedHeader) == "" {
		cfg.UserSystem.AuthProxyEmailVerifiedHeader = "X-User-Email-Verified"
	}
	if strings.TrimSpace(cfg.UserSystem.AuthProxyUserIDHeader) == "" {
		cfg.UserSystem.AuthProxyUserIDHeader = "X-User-Id"
	}
	if strings.TrimSpace(cfg.UserSystem.KratosSessionHeader) == "" {
		cfg.UserSystem.KratosSessionHeader = "X-Session-Token"
	}
	if strings.TrimSpace(cfg.UserSystem.KratosSessionCookie) == "" {
		cfg.UserSystem.KratosSessionCookie = "ory_kratos_session"
	}
	if strings.TrimSpace(cfg.OAuth2.Provider) == "" {
		cfg.OAuth2.Provider = "hydra"
	}
	if cfg.OAuth2.HydraRequestTimeoutSecond <= 0 {
		cfg.OAuth2.HydraRequestTimeoutSecond = 10
	}
	// Blank values fall back to the defaults; entries are checked by startup
	// validation, and only when token_sha256 enables the internal API.
	if strings.TrimSpace(cfg.OAuth2.InternalAPI.ClientID) == "" {
		cfg.OAuth2.InternalAPI.ClientID = DefaultOAuth2InternalAPIClientID
	}
	if len(cfg.OAuth2.InternalAPI.Audience) == 0 {
		cfg.OAuth2.InternalAPI.Audience = DefaultOAuth2InternalAPIAudience()
	}
	if strings.TrimSpace(cfg.Subscription.UserAgent) == "" {
		cfg.Subscription.UserAgent = "Haruki-Toolbox-Backend"
	}
	if cfg.Subscription.RequestTimeoutSecond <= 0 {
		cfg.Subscription.RequestTimeoutSecond = 5
	}
	if strings.TrimSpace(cfg.Afdian.APIBaseURL) == "" {
		cfg.Afdian.APIBaseURL = "https://afdian.com/api/open"
	}
	if cfg.Afdian.RequestTimeoutSecond <= 0 {
		cfg.Afdian.RequestTimeoutSecond = 10
	}
	if cfg.Afdian.SyncIntervalSeconds <= 0 {
		cfg.Afdian.SyncIntervalSeconds = 300
	}
	if cfg.Afdian.SyncIntervalSeconds < 60 {
		cfg.Afdian.SyncIntervalSeconds = 60
	}

	return nil
}
