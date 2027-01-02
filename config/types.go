package config

import "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils"

type RestoreSuiteConfig struct {
	StructuresFile map[string]string `yaml:"structures_file"`
}

// MongoDBConfig retains the legacy YAML namespace for private API credentials only.
// It no longer configures a database connection.
type MongoDBConfig struct {
	PrivateApiSecret    string `yaml:"private_api_secret"`
	PrivateApiUserAgent string `yaml:"private_api_user_agent"`
}

// GameDataConfig configures the dedicated PostgreSQL store for Project Sekai
// suite/mysekai game data. It is a SEPARATE pool from the Ent/user-system one:
// that pool speaks the lib/pq text protocol, and these reads move whole json
// columns as bytes.
// GameDataReadSource selects which datastore serves game-data reads.
type GameDataReadSource string

const (
	// GameDataReadPostgres is the post-cutover source.
	GameDataReadPostgres GameDataReadSource = "postgres"
)

type GameDataConfig struct {
	URL string `yaml:"url"`
	// ReadSource accepts only postgres; retained to reject stale Mongo deployments.
	ReadSource GameDataReadSource `yaml:"read_source"`
	// MaxConns is the pool ceiling. 0 leaves pgx's default (max(4, NumCPU)).
	MaxConns int `yaml:"max_conns"`
	// MinConns is how many connections are opened eagerly. 0 means "same as
	// MaxConns", which is the intended setting: pgx builds connections lazily,
	// so an unwarmed pool reports a spurious EmptyAcquireCount equal to the
	// worker count on the first burst after every restart.
	MinConns int `yaml:"min_conns"`
}

type RedisConfig struct {
	Host     string `yaml:"host"`
	Port     int    `yaml:"port"`
	Password string `yaml:"password"`
}

type WebhookConfig struct {
	Enabled bool `yaml:"enabled"`
}

type SponsorFramesConfig struct {
	Directory string `yaml:"directory"`
	PublicURL string `yaml:"public_url"`
}

type StaticImagesConfig struct {
	Directory string `yaml:"directory"`
}

type AfdianConfig struct {
	OAuthClientID        string `yaml:"oauth_client_id"`
	OAuthClientSecret    string `yaml:"oauth_client_secret"`
	OAuthRedirectURI     string `yaml:"oauth_redirect_uri"`
	UserID               string `yaml:"user_id"`
	APIToken             string `yaml:"api_token"`
	APIBaseURL           string `yaml:"api_base_url"`
	RequestTimeoutSecond int    `yaml:"request_timeout_seconds"`
	WebhookSecret        string `yaml:"webhook_secret"`
	SyncEnabled          bool   `yaml:"sync_enabled"`
	SyncIntervalSeconds  int    `yaml:"sync_interval_seconds"`
}

type ThirdPartyDataProviderConfig struct {
	Endpoint8823            string `yaml:"endpoint_8823"`
	Secret8823              string `yaml:"secret_8823"`
	SendJSONZstandard8823   bool   `yaml:"send_json_zstandard_8823"`
	CheckEnabled8823        bool   `yaml:"check_enabled_8823"`
	CheckURL8823            string `yaml:"check_url_8823"`
	RestoreSuite8823        bool   `yaml:"restore_suite_8823"`
	EndpointSakura          string `yaml:"endpoint_sakura"`
	SecretSakura            string `yaml:"secret_sakura"`
	SendJSONZstandardSakura bool   `yaml:"send_json_zstandard_sakura"`
	CheckEnabledSakura      bool   `yaml:"check_enabled_sakura"`
	CheckURLSakura          string `yaml:"check_url_sakura"`
	RestoreSuiteSakura      bool   `yaml:"restore_suite_sakura"`
	EndpointResona          string `yaml:"endpoint_resona"`
	SecretResona            string `yaml:"secret_resona"`
	SendJSONZstandardResona bool   `yaml:"send_json_zstandard_resona"`
	CheckEnabledResona      bool   `yaml:"check_enabled_resona"`
	CheckURLResona          string `yaml:"check_url_resona"`
	RestoreSuiteResona      bool   `yaml:"restore_suite_resona"`
}

type UserSystemConfig struct {
	DBType                       string     `yaml:"db_type"`
	DBURL                        string     `yaml:"db_url"`
	CloudflareSecret             string     `yaml:"cloudflare_secret"`
	TurnstileBypass              bool       `yaml:"turnstile_bypass"`
	SMTP                         SMTPConfig `yaml:"smtp"`
	SessionSignToken             string     `yaml:"session_sign_token"`
	AuthProvider                 string     `yaml:"auth_provider"`
	AuthProxyEnabled             bool       `yaml:"auth_proxy_enabled"`
	AuthProxyTrustedHeader       string     `yaml:"auth_proxy_trusted_header"`
	AuthProxyTrustedValue        string     `yaml:"auth_proxy_trusted_value"`
	AuthProxySubjectHeader       string     `yaml:"auth_proxy_subject_header"`
	AuthProxyNameHeader          string     `yaml:"auth_proxy_name_header"`
	AuthProxyEmailHeader         string     `yaml:"auth_proxy_email_header"`
	AuthProxyEmailVerifiedHeader string     `yaml:"auth_proxy_email_verified_header"`
	AuthProxyUserIDHeader        string     `yaml:"auth_proxy_user_id_header"`
	AuthProxySessionHeader       string     `yaml:"auth_proxy_session_header"`
	KratosPublicURL              string     `yaml:"kratos_public_url"`
	KratosAdminURL               string     `yaml:"kratos_admin_url"`
	KratosRequestTimeout         int        `yaml:"kratos_request_timeout_seconds"`
	KratosSessionHeader          string     `yaml:"kratos_session_header"`
	KratosSessionCookie          string     `yaml:"kratos_session_cookie"`
	KratosAutoLinkByEmail        bool       `yaml:"kratos_auto_link_by_email"`
	KratosAutoProvisionUser      bool       `yaml:"kratos_auto_provision_user"`
	AvatarSaveDir                string     `yaml:"avatar_save_dir"`
	AvatarURL                    string     `yaml:"avatar_url"`
	FrontendURL                  string     `yaml:"frontend_url"`
	TrustedBrowserOrigins        []string   `yaml:"trusted_browser_origins"`
	SocialPlatformVerifyToken    string     `yaml:"social_platform_verify_token"`

	// AuthProxyPreviousTrustedValue is accepted besides AuthProxyTrustedValue,
	// so that the proxy and the backend need not change the secret at the same
	// moment. Set only while the secret is being changed.
	AuthProxyPreviousTrustedValue string `yaml:"auth_proxy_previous_trusted_value"`

	// KratosBrowserURL is where browsers reach Kratos. Only
	// oauth2.login_transactions needs it.
	KratosBrowserURL string `yaml:"kratos_browser_url"`

	// KratosRecoveryTokenSHA256 is the hex SHA-256 (64 characters) of the
	// bearer token with which Kratos asks whether the backend began a recovery
	// and tells it what somebody changed in the settings; the token itself never
	// goes into backend config. While it is empty, Kratos gets no answer and
	// refuses the recovery, and nobody gets a mail about a change.
	KratosRecoveryTokenSHA256 string `yaml:"kratos_recovery_hook_token_sha256"`
}

type BackendConfig struct {
	Host string `yaml:"host"`
	Port int    `yaml:"port"`
	// InternalPort is a second port on Host for the routes that only the
	// identity services call. It speaks plain HTTP and must never be published.
	// Zero opens no second port.
	InternalPort    int    `yaml:"internal_port"`
	SSL             bool   `yaml:"ssl"`
	SSLCert         string `yaml:"ssl_cert"`
	SSLKey          string `yaml:"ssl_key"`
	AutoMigrate     bool   `yaml:"auto_migrate"`
	ShutdownTimeout int    `yaml:"shutdown_timeout_seconds"`
	// TransferDrainTimeout bounds how long a stopping process waits, counted
	// from the stop signal, for inherit jobs whose transfer the game has been
	// asked to execute (default 150). Until such a job ends, the only copy of
	// the account's new credential may be in this process. The wait is skipped
	// when no such job is running. The container's stop grace period must be
	// longer than this plus ShutdownTimeout.
	TransferDrainTimeout int      `yaml:"transfer_drain_timeout_seconds"`
	LogLevel             string   `yaml:"log_level"`
	MainLogFile          string   `yaml:"main_log_file"`
	AccessLog            string   `yaml:"access_log"`
	AccessLogPath        string   `yaml:"access_log_path"`
	CSPConnectSrc        []string `yaml:"csp_connect_src"`
	EnableTrustProxy     bool     `yaml:"enable_trust_proxy"`
	TrustProxies         []string `yaml:"trusted_proxies"`
	ProxyHeader          string   `yaml:"proxy_header"`
	BackendURL           string   `yaml:"backend_url"`
	BackendCDNURL        string   `yaml:"backend_cdn_url"`
	// ProfilingEnabled turns on opt-in performance instrumentation: slow-request
	// autopsies and a shorter interval of the stats sampler, which otherwise logs
	// every five minutes. Off by default; safe to flip on during an incident to
	// diagnose resource saturation.
	ProfilingEnabled bool `yaml:"profiling_enabled"`
	// ProfilingIntervalSeconds is how often the stats sampler logs while profiling
	// is enabled (default 15s).
	ProfilingIntervalSeconds int `yaml:"profiling_interval_seconds"`
	// DiagnosticsPort is the port on 127.0.0.1 of the diagnostics listener
	// (default 6060, or 6061 if Port is 6060). The runtime setting
	// diagnosticsEnabled opens and closes it.
	DiagnosticsPort int `yaml:"diagnostics_port"`
	// ReadTimeoutSeconds bounds reading one request, headers and body (default
	// 120). IdleTimeoutSeconds bounds waiting for the next request on a keep-alive
	// connection (default 120). WriteTimeoutSeconds bounds writing the response,
	// starting after the handler returns (default 60). Zero or negative selects
	// the default.
	ReadTimeoutSeconds  int `yaml:"read_timeout_seconds"`
	WriteTimeoutSeconds int `yaml:"write_timeout_seconds"`
	IdleTimeoutSeconds  int `yaml:"idle_timeout_seconds"`
}

type SMTPConfig struct {
	SMTPAddr       string `yaml:"smtp_addr"`
	SMTPPort       int    `yaml:"smtp_port"`
	SMTPMail       string `yaml:"smtp_mail"`
	SMTPPass       string `yaml:"smtp_pass"`
	MailName       string `yaml:"mail_name"`
	TimeoutSeconds int    `yaml:"timeout_seconds"`
}

type HarukiBotConfig struct {
	DBURL               string `yaml:"db_url"`
	EnableRegistration  bool   `yaml:"enable_registration"`
	CredentialSignToken string `yaml:"credential_sign_token"`
}

// IDPConfig configures what the identity provider remembers about logins. It is
// a database of its own, with its own role, and shares nothing with the toolbox.
type IDPConfig struct {
	DBURL string `yaml:"db_url"`
	// LoginHookToken is what Kratos sends with every sign-in it reports. Empty
	// turns the reports off. The same value goes into Kratos's configuration.
	LoginHookToken string `yaml:"login_hook_token"`
}

// BotSecurityConfig configures the collection of bot security alerts that
// Haruki Cloud raises when a bot or source crosses a threshold.
type BotSecurityConfig struct {
	// IngestTokenSHA256 is the hex SHA-256 (64 characters) of the bearer
	// token Cloud sends to POST /internal/bot-security/alerts; the token
	// itself never goes into backend config. Empty leaves the route
	// unregistered.
	IngestTokenSHA256 string `yaml:"ingest_token_sha256"`
}

// EventTrackerConfig configures what Event Tracker may ask this backend.
type EventTrackerConfig struct {
	// BindingCheckTokenSHA256 is the hex SHA-256 (64 characters) of the bearer
	// token Event Tracker sends when it asks whether a user has bound a game
	// account; the token itself never goes into backend config. Empty leaves
	// the route unregistered.
	BindingCheckTokenSHA256 string `yaml:"binding_check_token_sha256"`
}

// StoryConfig drives the story player support: the AI translation of JP
// stories that have no official Chinese text.
type StoryConfig struct {
	// Enabled registers the /api/misc/story routes.
	Enabled bool `yaml:"enabled"`
	// RegistryBaseURL is the Haruki master registry CDN face
	// (e.g. https://sekai-api-cdn.haruki.seiunx.com).
	RegistryBaseURL string `yaml:"registry_base_url"`
	// AssetBaseURL serves "<region>-assets/<path>" (scenario JSON for
	// translation and alignment checks).
	AssetBaseURL string               `yaml:"asset_base_url"`
	UserAgent    string               `yaml:"user_agent"`
	Translation  StoryTranslateConfig `yaml:"translation"`
}

// StoryTranslateConfig configures the background translator and the
// OpenAI-compatible LLM endpoint it calls.
type StoryTranslateConfig struct {
	Enabled bool `yaml:"enabled"`
	// IntervalMinutes between scans for JP-only stories without a translation.
	IntervalMinutes int `yaml:"interval_minutes"`
	// MaxEpisodesPerRun caps one scan's work (0 = no cap).
	MaxEpisodesPerRun int `yaml:"max_episodes_per_run"`
	// Concurrency is how many series are translated at once (default 1);
	// episodes of one series always go in order.
	Concurrency int    `yaml:"concurrency"`
	LLMBaseURL  string `yaml:"llm_base_url"`
	LLMAPIKey   string `yaml:"llm_api_key"`
	LLMModel    string `yaml:"llm_model"`
	// LLMTimeoutSeconds bounds one streamed completion.
	LLMTimeoutSeconds int `yaml:"llm_timeout_seconds"`
	// ChunkLines splits long episodes into calls of at most this many lines.
	ChunkLines int `yaml:"chunk_lines"`
}

type SubscriptionConfig struct {
	HMESInternalBaseURL  string `yaml:"hmes_internal_base_url"`
	HMESInternalToken    string `yaml:"hmes_internal_token"`
	UserAgent            string `yaml:"user_agent"`
	RequestTimeoutSecond int    `yaml:"request_timeout_seconds"`
}

type HarukiProxyConfig struct {
	// The shared-key (v2) settings user_agent, version, secret and
	// unpack_key are gone with the shared-key upload channel; old config
	// files that still set them load unchanged and the values are ignored.
	V3ClientPolicy *HarukiProxyClientPolicy `yaml:"v3_client_policy"`
}

type SekaiClientConfig struct {
	ENServerAPIHost              string                   `yaml:"en_server_api_host"`
	JPServerAPIHost              string                   `yaml:"jp_server_api_host"`
	TWServerAPIHost              string                   `yaml:"tw_server_api_host"`
	TWServerAPIHost2             string                   `yaml:"tw_server_api_host_2"`
	KRServerAPIHost              string                   `yaml:"kr_server_api_host"`
	KRServerAPIHost2             string                   `yaml:"kr_server_api_host_2"`
	CNServerAPIHost              string                   `yaml:"cn_server_api_host"`
	CNServerAPIHost2             string                   `yaml:"cn_server_api_host_2"`
	JPServerInheritToken         string                   `yaml:"jp_server_inherit_token"`
	ENServerInheritToken         string                   `yaml:"en_server_inherit_token"`
	JPServerAppVersionUrl        string                   `yaml:"jp_server_app_version_url"`
	ENServerAppVersionUrl        string                   `yaml:"en_server_app_version_url"`
	JPServerInheritClientHeaders map[string]string        `yaml:"jp_server_inherit_client_headers"`
	ENServerInheritClientHeaders map[string]string        `yaml:"en_server_inherit_client_headers"`
	InheritPacing                SekaiInheritPacingConfig `yaml:"inherit_pacing"`
}

// Default inherit pauses, in milliseconds. They are the pacing the inherit
// flow has used since its first release, modelled on the real client. Do not
// shorten them here: whether the game servers tolerate faster pacing is an
// open owner decision (anti-cheat risk), to be made per deployment through
// the config.
const (
	DefaultInheritPauseAfterCheckMS    = 1000
	DefaultInheritPauseBeforeLoginMS   = 2000
	DefaultInheritPauseSuiteFollowupMS = 1000
)

// SekaiInheritPacingConfig sets the pauses an inherit makes between game API
// calls, in milliseconds. A value of 0 or less keeps the default.
type SekaiInheritPacingConfig struct {
	// AfterInheritCheckMS separates the checking inherit call
	// (isExecuteInherit=False) from the executing one.
	AfterInheritCheckMS int `yaml:"after_inherit_check_ms"`
	// BeforeLoginMS separates the executing inherit call from the login.
	BeforeLoginMS int `yaml:"before_login_ms"`
	// SuiteFollowupMS is each of the three pauses around the follow-up calls
	// after the suite request.
	SuiteFollowupMS int `yaml:"suite_followup_ms"`
}

type SekaiAPIConfig struct {
	APIEndpoint string `yaml:"api_endpoint"`
	APIToken    string `yaml:"api_token"`
	// BackupEndpoint is a standby entry node called with the same token, only
	// while there is no route to api_endpoint (refused, reset, connect timeout,
	// EOF before a response). Empty disables failover.
	BackupEndpoint string `yaml:"backup_endpoint"`
	// ProfileViewTimeoutSeconds bounds an owned-account profile view (default 5).
	ProfileViewTimeoutSeconds int `yaml:"profile_view_timeout_seconds"`
	// ProfileViewTimeoutSecondsByServer overrides it per server ("tw": 6). TW is
	// never bounded below 5 s.
	ProfileViewTimeoutSecondsByServer map[string]int `yaml:"profile_view_timeout_seconds_by_server"`
	// VerifyTimeoutSeconds bounds the binding verification lookup (default 10).
	VerifyTimeoutSeconds int `yaml:"verify_timeout_seconds"`
	// ProfileCacheTTLSeconds is how long a successful profile view is reused
	// (default 60; negative disables the cache).
	ProfileCacheTTLSeconds int `yaml:"profile_cache_ttl_seconds"`
}

type OthersConfig struct {
	// AllowedKeys controls top-level field projection for owned-account reads
	// and for Suite reads through the public and OAuth2 APIs.
	//
	// DeprecatedPublicAPIAllowedKeys is the former name of the same field, still
	// read so an existing config file keeps working; it is folded into
	// AllowedKeys during normalisation.
	AllowedKeys                    []string `yaml:"allowed_keys"`
	DeprecatedPublicAPIAllowedKeys []string `yaml:"public_api_allowed_keys"`
}

type OAuth2Config struct {
	Provider                  string `yaml:"provider"`
	HydraPublicURL            string `yaml:"hydra_public_url"`
	HydraBrowserURL           string `yaml:"hydra_browser_url"`
	HydraAdminURL             string `yaml:"hydra_admin_url"`
	HydraGrantStoreURL        string `yaml:"hydra_grant_store_url"`
	HydraClientID             string `yaml:"hydra_client_id"`
	HydraClientSecret         string `yaml:"hydra_client_secret"`
	HydraRequestTimeoutSecond int    `yaml:"hydra_request_timeout_seconds"`
	// EnforceFreshLogin makes a login request with prompt=login or max_age
	// refuse a sign-in that is older (403 fresh_login_required). Off by
	// default: a frontend that does not know the code leaves signed-in users
	// at an error.
	EnforceFreshLogin bool `yaml:"enforce_fresh_login"`
	// RememberLoginSession has Hydra remember every login, which RP-initiated
	// logout needs to reach the logout page.
	RememberLoginSession bool `yaml:"remember_login_session"`
	// LoginTransactions answers the login page from the identity state: which
	// sign-in belongs to which request, when a second factor was used, and
	// which account was signed in before. It needs idp.login_hook_token and
	// user_system.kratos_browser_url, and takes the place of EnforceFreshLogin.
	LoginTransactions bool `yaml:"login_transactions"`
	// FirstPartyClients are the client IDs of our own applications. Their users
	// are not asked for consent, and their ID tokens carry seiunx_auth. A client
	// that has no secret does not count, whatever the list says. It needs
	// LoginTransactions.
	FirstPartyClients []string `yaml:"first_party_clients"`
	// LinkedLogout has a logout, every revocation of all sessions of a user here,
	// but for a ban, and the deletion of a user end the applications' logins that
	// came from the same account sessions. It needs LoginTransactions and
	// RememberLoginSession.
	LinkedLogout bool `yaml:"linked_logout"`
	// DeviceFlow configures the RFC 8628 device authorization grant.
	DeviceFlow OAuth2DeviceFlowConfig `yaml:"device_flow"`
	// InternalAPI configures POST /internal/oauth2/introspect.
	InternalAPI OAuth2InternalAPIConfig `yaml:"internal_api"`
}

// OAuth2InternalAPIConfig configures the internal token introspection API that
// our own services (Sekai Station) call. It is reachable only on the private
// network / compose network, never via the public proxy: Oathkeeper has no
// rule for it.
type OAuth2InternalAPIConfig struct {
	// TokenSHA256 is the hex SHA-256 (64 characters) of the internal token
	// (sent as a Bearer token or as the HTTP Basic password); the token itself
	// never goes into backend config. Empty leaves the route unregistered.
	TokenSHA256 string `yaml:"token_sha256"`
	// ClientID is the only HTTP Basic username accepted, so an RFC 7662
	// client can authenticate as client_id:token. Empty means
	// DefaultOAuth2InternalAPIClientID.
	ClientID string `yaml:"client_id"`
	// Audience is returned as "aud" in every active answer. The endpoint
	// vouches for tokens to its single internal caller, so it names that
	// caller, not the audience Hydra granted. Empty means
	// DefaultOAuth2InternalAPIAudience.
	Audience []string `yaml:"audience"`
}

// DefaultOAuth2InternalAPIClientID names the internal API's only caller,
// Sekai Station.
const DefaultOAuth2InternalAPIClientID = "station"

// DefaultOAuth2InternalAPIAudience returns a fresh copy of the default
// oauth2.internal_api.audience.
func DefaultOAuth2InternalAPIAudience() []string {
	return []string{"station"}
}

// OAuth2DeviceFlowConfig is the startup configuration of the device
// authorization grant. It is validated only when Enabled is true; the runtime
// switch oauth2DeviceFlowEnabled must also be on for the flow to answer.
type OAuth2DeviceFlowConfig struct {
	Enabled bool `yaml:"enabled"`
	// ClientAllowlist empty means every client holding the device grant.
	ClientAllowlist []string `yaml:"client_allowlist"`
	// VerificationURL empty means {user_system.frontend_url}/device.
	VerificationURL string `yaml:"verification_url"`
	// HydraIssuerURL empty means oauth2.hydra_browser_url.
	HydraIssuerURL string `yaml:"hydra_issuer_url"`
	// AllowedOrigins empty means [origin(user_system.frontend_url)].
	AllowedOrigins []string `yaml:"allowed_origins"`

	// The user-code alphabet, length and lifetime must equal Hydra's
	// OAUTH2_DEVICE_AUTHORIZATION_USER_CODE_* and TTL_DEVICE_USER_CODE.
	UserCodeCharset string `yaml:"user_code_charset"`
	UserCodeLength  int    `yaml:"user_code_length"`
	// UserCodeTTL is a Go duration, parsed by startup validation.
	UserCodeTTL string `yaml:"user_code_ttl"`

	MinPollIntervalSeconds       int `yaml:"min_poll_interval_seconds"`
	ClaimTTLSeconds              int `yaml:"claim_ttl_seconds"`
	ApproveLeaseSeconds          int `yaml:"approve_lease_seconds"`
	ApprovalTimeoutSeconds       int `yaml:"approval_timeout_seconds"`
	MinRemainingSecondsToApprove int `yaml:"min_remaining_seconds_to_approve"`
	MaxApproveAttempts           int `yaml:"max_approve_attempts"`
	RecordGraceSeconds           int `yaml:"record_grace_seconds"`
	ReaperIntervalSeconds        int `yaml:"reaper_interval_seconds"`
	ReaperGraceSeconds           int `yaml:"reaper_grace_seconds"`

	Limits OAuth2DeviceFlowLimits `yaml:"limits"`
}

// OAuth2DeviceFlowLimits are the device-flow rate limits. Windows are 10
// minutes except the per-day limits.
type OAuth2DeviceFlowLimits struct {
	// Warn-only counters for device/auth.
	AuthAttemptUnknownClientWarnPer10m int `yaml:"auth_attempt_unknown_client_warn_per_10m"`
	AuthAttemptClientWarnMultiplier    int `yaml:"auth_attempt_client_warn_multiplier"`
	// AuthIssuedGlobalPer10m bounds the public and confidential pools together
	// and feeds the brute-force budget check.
	AuthIssuedGlobalPer10m        int `yaml:"auth_issued_global_per_10m"`
	AuthIssuedPublicPer10m        int `yaml:"auth_issued_public_per_10m"`
	AuthIssuedConfidentialPer10m  int `yaml:"auth_issued_confidential_per_10m"`
	AuthIssuedClientDefaultPer10m int `yaml:"auth_issued_client_default_per_10m"`
	LookupUserPer10m              int `yaml:"lookup_user_per_10m"`
	LookupFailUserPer10m          int `yaml:"lookup_fail_user_per_10m"`
	LookupFailUserPerDay          int `yaml:"lookup_fail_user_per_day"`
	LookupFailGlobalPer10m        int `yaml:"lookup_fail_global_per_10m"`
	DecisionUserPerDay            int `yaml:"decision_user_per_day"`
	MaxSlowDown                   int `yaml:"max_slow_down"`
	MaxIntervalSeconds            int `yaml:"max_interval_seconds"`
}

type RestoreMysekaiConfig struct {
	StructuresFile map[string]string `yaml:"structures_file"`
}

type Config struct {
	// Warnings are for the log at the start: what the configuration says without
	// any effect. They name settings and never contain a value.
	Warnings []string `yaml:"-"`

	Crypto         map[string]utils.CryptoMaterial `yaml:"crypto"`
	MysekaiRestore RestoreMysekaiConfig            `yaml:"restore_mysekai"`
	Proxy          string                          `yaml:"proxy"`
	// InheritCaptchaServiceURL is the WebSocket base of the JP inherit-captcha
	// service (on the inherit egress) that the captcha socket is proxied to.
	InheritCaptchaServiceURL string `yaml:"inherit_captcha_service_url"`
	// InheritWAFSolverURL is the private HTTP base of the automatic JP WAF
	// solver. Its browser must leave through the same address as JP game calls.
	InheritWAFSolverURL string `yaml:"inherit_waf_solver_url"`
	InheritWAFSolverKey string `yaml:"inherit_waf_solver_key"`

	MongoDB                MongoDBConfig                `yaml:"mongodb"`
	GameData               GameDataConfig               `yaml:"game_data"`
	Redis                  RedisConfig                  `yaml:"redis"`
	Webhook                WebhookConfig                `yaml:"webhook"`
	SponsorFrames          SponsorFramesConfig          `yaml:"sponsor_frames"`
	StaticImages           StaticImagesConfig           `yaml:"static_images"`
	Afdian                 AfdianConfig                 `yaml:"afdian"`
	Backend                BackendConfig                `yaml:"backend"`
	UserSystem             UserSystemConfig             `yaml:"user_system"`
	OAuth2                 OAuth2Config                 `yaml:"oauth2"`
	Others                 OthersConfig                 `yaml:"others"`
	SekaiClient            SekaiClientConfig            `yaml:"sekai_client"`
	SekaiAPI               SekaiAPIConfig               `yaml:"sekai_api"`
	HarukiProxy            HarukiProxyConfig            `yaml:"haruki_proxy"`
	ThirdPartyDataProvider ThirdPartyDataProviderConfig `yaml:"third_party_data_provider"`
	RestoreSuite           RestoreSuiteConfig           `yaml:"restore_suite"`
	HarukiBot              HarukiBotConfig              `yaml:"haruki_bot"`
	IDP                    IDPConfig                    `yaml:"idp"`
	Subscription           SubscriptionConfig           `yaml:"subscription"`
	BotSecurity            BotSecurityConfig            `yaml:"bot_security"`
	EventTracker           EventTrackerConfig           `yaml:"event_tracker"`
	Story                  StoryConfig                  `yaml:"story"`
	InheritVault           InheritVaultConfig           `yaml:"inherit_vault"`
	InternalUpload         InternalUploadConfig         `yaml:"internal_upload"`
	UploadLimits           UploadLimitsConfig           `yaml:"upload_limits"`
	LogRetention           LogRetentionConfig           `yaml:"log_retention"`
}

// LogRetentionConfig is how many days the rows of the log tables are kept. A
// key that is left out keeps its default; 0 keeps the rows forever.
type LogRetentionConfig struct {
	UploadLogsDays int `yaml:"upload_logs_days"`
	// SystemLogsUploadDays is for the system_logs rows of uploads (action
	// user.upload.*), which mostly repeat a row of upload_logs.
	SystemLogsUploadDays int `yaml:"system_logs_upload_days"`
	// SystemLogsDays is for all other system_logs rows.
	SystemLogsDays int `yaml:"system_logs_days"`
	RiskEventsDays int `yaml:"risk_events_days"`
	// BotSecurityAlertsDays is for alerts of every status, open ones included.
	BotSecurityAlertsDays int `yaml:"bot_security_alerts_days"`
}

// UploadLimitsConfig bounds what one uploaded game document may cost. Uploads
// are encrypted with the public game client key, so whoever may upload chooses
// the content, and a small payload can decode into gigabytes. Every value that
// is not positive takes its default; the defaults leave a wide margin over real
// documents, and a refusal logs the counts it saw.
type UploadLimitsConfig struct {
	// MaxBodyMiB is the largest upload request, and the largest answer of a game
	// server to the iOS proxy or an inherit. Routes that take no game document have
	// much smaller limits of their own.
	MaxBodyMiB int `yaml:"max_body_mib"`
	// MaxDecodedValues counts everything in the decoded document, map keys,
	// nil and empty containers included.
	MaxDecodedValues int `yaml:"max_decoded_values"`
	MaxDecodedMaps   int `yaml:"max_decoded_maps"`
	// MaxRestoredRows counts the positional rows turned into maps for the
	// regions with a structure file, nested rows included.
	MaxRestoredRows int `yaml:"max_restored_rows"`
	// MaxCompactColumns counts the columns of one compact value, when it is
	// stored and when it is read back.
	MaxCompactColumns int `yaml:"max_compact_columns"`
	// LargeDocumentsMiB is the memory all large uploads in progress may take
	// together, estimated from their content. A larger one is processed alone;
	// the others wait. Uploads of ordinary size do not count.
	LargeDocumentsMiB int `yaml:"large_documents_mib"`
}

// InheritVaultConfig points at the inherit vault master key. The key is read
// from a file so it never sits in the YAML or the environment itself.
type InheritVaultConfig struct {
	// MasterKeyFile holds exactly 32 bytes (raw, hex or base64). Empty
	// disables inherit jobs and the vault.
	MasterKeyFile string `yaml:"master_key_file"`
	// MasterKeyVersion is recorded with every key it wraps; defaults to 1.
	MasterKeyVersion int `yaml:"master_key_version"`
}

// InternalUploadConfig configures the internal upload endpoint for trusted
// services of our own.
type InternalUploadConfig struct {
	// TokenSHA256File names a file holding the hex SHA-256 (64 characters) of
	// the service token; the token itself never goes into backend config.
	// Empty leaves the route unregistered; an unreadable or malformed file
	// also leaves it unregistered and is logged at startup.
	TokenSHA256File string `yaml:"token_sha256_file"`
}

var Cfg Config
