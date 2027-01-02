package bootstrap

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	harukiAPI "github.com/Team-Haruki/Haruki-Toolbox-Backend/api"
	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	botSecurityModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/botsecurity"
	imagesModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/images"
	iosModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/ios"
	miscModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/misc"
	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	sponsorModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/sponsor"
	storyModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/story"
	ticketsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/tickets"
	uploadModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/upload"
	userPasswordResetModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userpasswordreset"
	userProfileModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userprofile"
	userSocialModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usersocial"
	userSponsorModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usersponsor"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/avatar"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/idp"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/inheritvault"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/logretention"
	harukiHandler "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/msgpackcodec"
	dbManager "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	harukiSekai "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"
	harukiHttp "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/http"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
)

// Build validates cfg and assembles the server, workers, and external resources.
// If assembly fails, every resource acquired so far is released before Build
// returns. The returned Application owns all successfully assembled resources.
func Build(cfg harukiConfig.Config) (*Application, error) {
	proxyPolicy, err := compileHarukiProxyPolicy(cfg)
	if err != nil {
		return nil, err
	}
	if err := validateOAuth2ProviderConfig(cfg); err != nil {
		return nil, err
	}
	if err := validateUserSystemConfig(cfg); err != nil {
		return nil, err
	}
	if err := validateBackendConfig(cfg); err != nil {
		return nil, err
	}
	if err := validateBotRegistrationConfig(cfg); err != nil {
		return nil, err
	}
	if err := validateOAuth2DeviceFlowConfig(cfg); err != nil {
		return nil, err
	}
	if err := validateOAuth2InternalAPIConfig(cfg); err != nil {
		return nil, err
	}
	if err := validateRecoveryHookConfig(cfg); err != nil {
		return nil, err
	}
	if err := validateLoginTransactionConfig(cfg); err != nil {
		return nil, err
	}
	if err := validateBotSecurityConfig(cfg); err != nil {
		return nil, err
	}
	bindingCheckToken, err := eventTrackerBindingCheckToken(cfg)
	if err != nil {
		return nil, err
	}
	if err := validateInheritWAFSolverConfig(cfg); err != nil {
		return nil, err
	}
	if err := validateLogRetentionConfig(cfg); err != nil {
		return nil, err
	}

	if strings.TrimSpace(cfg.Backend.BackendURL) == "" {
		return nil, fmt.Errorf("backend.backend_url is required as the OAuth2 resource audience")
	}
	if strings.TrimSpace(cfg.GameData.URL) == "" {
		return nil, fmt.Errorf("game_data.url is required")
	}

	application := &Application{
		shutdownTimeout:      time.Duration(cfg.Backend.ShutdownTimeout) * time.Second,
		transferDrainTimeout: time.Duration(cfg.Backend.TransferDrainTimeout) * time.Second,
	}
	buildComplete := false
	defer func() {
		if !buildComplete {
			workersErr := application.stopAndWaitWorkers()
			if application.drainBackgroundTasks() == nil && workersErr == nil {
				_ = application.closeResources()
			}
		}
	}()

	resources, err := acquireApplicationResources(cfg, application)
	if err != nil {
		return nil, err
	}

	// Ory session wiring remains in the composition root so every HTTP module
	// shares the same trusted-header and Kratos integration.
	sessionHandler := newSessionHandler(cfg, resources.redisClient.Redis, resources.toolboxClient)
	warnAboutPreviousAuthProxySecret(cfg, resources.logger)

	if err := resources.acquireHTTPResources(cfg, application); err != nil {
		return nil, err
	}
	if err := resources.acquireBotDatabase(cfg, application); err != nil {
		return nil, err
	}
	if err := resources.acquireIdentityStore(cfg, application); err != nil {
		return nil, err
	}

	// PostgreSQL owns runtime settings after a one-time import of the Redis record.
	runtimeCtx, cancelRuntimeInit := startupContext()
	runtimeConfig, err := newDurableRuntimeConfigService(runtimeCtx, cfg, resources.toolboxSQLDB, resources.redisClient)
	cancelRuntimeInit()
	if err != nil {
		return nil, fmt.Errorf("init durable runtime settings: %w", err)
	}
	apiHelper := harukiAPIHelper.NewHarukiToolboxRouterHelpers(
		resources.fiberApp,
		resources.databaseManager,
		resources.smtpClient,
		sessionHandler,
		resources.sekaiAPIClient,
		runtimeConfig,
	)
	apiHelper.BotRegistrationEnabled = cfg.HarukiBot.EnableRegistration
	apiHelper.BotCredentialSignToken = cfg.HarukiBot.CredentialSignToken
	turnstileVerifier := harukiCloudflare.NewClient(harukiCloudflare.Config{
		Secret:  cfg.UserSystem.CloudflareSecret,
		Bypass:  cfg.UserSystem.TurnstileBypass,
		Proxy:   cfg.Proxy,
		Timeout: 5 * time.Second,
	})
	suiteRestoreService := harukiHandler.NewSuiteRestoreService(harukiHandler.SuiteRestoreServiceOptions{
		MysekaiRestorer: resources.mysekaiRestorer,
		StructuresFile:  cfg.RestoreSuite.StructuresFile,
		MaxRows:         cfg.UploadLimits.MaxRestoredRows,
	})
	application.backgroundTasks = harukiBackground.NewTaskGroup(func(name string, recovered any) {
		harukiBackground.LogPanic("background task "+name, recovered)
	})
	uploadFanout := application.newUploadFanout()
	afdianConfig := sponsorModule.NewAfdianConfig(sponsorModule.AfdianConfigOptions{
		UserID:         cfg.Afdian.UserID,
		APIToken:       cfg.Afdian.APIToken,
		APIBaseURL:     cfg.Afdian.APIBaseURL,
		RequestTimeout: time.Duration(cfg.Afdian.RequestTimeoutSecond) * time.Second,
		WebhookSecret:  cfg.Afdian.WebhookSecret,
		SyncEnabled:    cfg.Afdian.SyncEnabled,
		SyncInterval:   time.Duration(cfg.Afdian.SyncIntervalSeconds) * time.Second,
	})
	// One HydraConfig serves the routes and the device-flow reaper.
	hydraConfig, err := application.buildHydraProviderConfig(cfg, resources.hydraGrantLocks, resources.redisClient)
	if err != nil {
		return nil, err
	}
	if cfg.OAuth2.LinkedLogout {
		sessionHandler.SessionsRevoked = oauth2Module.EndHydraSessionsOfIdentity(hydraConfig, resources.identityStore)
	}
	storyService, err := storyModule.New(cfg.Story, resources.toolboxClient, harukiLogger.NewLoggerFromGlobal("Story"))
	if err != nil {
		return nil, err
	}
	frameCatalog, err := userSponsorModule.NewCatalog(cfg.SponsorFrames.Directory, cfg.SponsorFrames.PublicURL)
	if err != nil {
		return nil, err
	}
	inheritVaultLogger := harukiLogger.NewLoggerFromGlobal("InheritVault")
	inheritVault := newInheritVaultStore(cfg, resources, inheritVaultLogger)
	deviceFlowLogger := harukiLogger.NewLoggerFromGlobal("OAuth2Device")
	deviceFlowConfig := newOAuth2DeviceFlowConfig(cfg, deviceFlowLogger)
	userProfileConfig := userProfileModule.NewConfig(userProfileModule.ConfigOptions{
		AvatarSaveDir: cfg.UserSystem.AvatarSaveDir,
		AvatarBaseURL: cfg.UserSystem.AvatarURL,
	})
	harukiAPI.RegisterRoutes(apiHelper, harukiAPI.Dependencies{
		HarukiProxyV3ClientPolicy: proxyPolicy,
		DataSync:                  harukiHandler.NewDataSyncConfig(cfg.ThirdPartyDataProvider),
		BackgroundTasks:           application.backgroundTasks,
		TurnstileVerifier:         turnstileVerifier,
		UserDataBuilder:           harukiAPIHelper.NewUserDataBuilder(cfg.UserSystem.AvatarURL),
		AfdianConfig:              afdianConfig,
		SponsorFrames:             frameCatalog,
		AfdianOAuth:               userSponsorModule.OAuthConfig{ClientID: cfg.Afdian.OAuthClientID, ClientSecret: cfg.Afdian.OAuthClientSecret, RedirectURI: cfg.Afdian.OAuthRedirectURI},
		MiscAssets: miscModule.NewAssetsConfig(miscModule.AssetsConfigOptions{
			AvatarBaseURL: cfg.UserSystem.AvatarURL,
		}),
		Images: imagesModule.Config{
			AvatarDirectory: userProfileConfig.AvatarSaveDir(),
			StaticDirectory: strings.TrimSpace(cfg.StaticImages.Directory),
		},
		IOSEndpoints: iosModule.NewEndpointConfig(iosModule.EndpointConfigOptions{
			BackendURL:    cfg.Backend.BackendURL,
			BackendCDNURL: cfg.Backend.BackendCDNURL,
		}),
		HydraConfig:         hydraConfig,
		OAuth2DeviceFlow:    deviceFlowConfig,
		OAuth2InternalAPI:   newOAuth2InternalAPIConfig(cfg),
		OAuth2Login:         newOAuth2LoginPolicy(cfg, resources.identityStore),
		BotSecurityIngest:   newBotSecurityIngestConfig(cfg),
		RecoveryHook:        newRecoveryHookConfig(cfg),
		BindingCheckToken:   bindingCheckToken,
		InternalUpload:      newInternalUploadConfig(cfg, harukiLogger.NewLoggerFromGlobal("InternalUpload")),
		OAuth2AvatarBaseURL: cfg.UserSystem.AvatarURL,
		UploadHTTPClient:    harukiHttp.NewClient(strings.TrimSpace(cfg.Proxy), 15*time.Second),
		UploadLogger:        harukiLogger.NewLoggerFromGlobal("SekaiDataHandler"),
		BirthdaySubscription: harukiHandler.NewBirthdaySubscriptionConfig(harukiHandler.BirthdaySubscriptionConfigOptions{
			HMESInternalBaseURL: cfg.Subscription.HMESInternalBaseURL,
			HMESInternalToken:   cfg.Subscription.HMESInternalToken,
			UserAgent:           cfg.Subscription.UserAgent,
			RequestTimeout:      time.Duration(cfg.Subscription.RequestTimeoutSecond) * time.Second,
		}),
		SuiteRestoreService: suiteRestoreService,
		ServerCryptor: harukiSekai.NewServerCryptor(harukiSekai.ServerCryptorConfig{
			Regions: cfg.CryptoRegions(),
			DecodeLimits: msgpackcodec.Limits{
				MaxValues: cfg.UploadLimits.MaxDecodedValues,
				MaxMaps:   cfg.UploadLimits.MaxDecodedMaps,
			},
			MaxDocumentBytes: uploadBodyLimit(cfg),
		}),
		UploadDocumentBudget:     harukiHandler.NewDocumentBudget(int64(cfg.UploadLimits.LargeDocumentsMiB) << 20),
		UploadFanout:             uploadFanout,
		UploadProxy:              cfg.Proxy,
		InheritPacing:            harukiSekai.InheritPacingFromConfig(cfg.SekaiClient.InheritPacing),
		SekaiClient:              cfg.SekaiClient,
		InheritCaptchaServiceURL: cfg.InheritCaptchaServiceURL,
		InheritWAFSolverURL:      cfg.InheritWAFSolverURL,
		InheritWAFSolverKey:      cfg.InheritWAFSolverKey,
		UserProfileConfig:        userProfileConfig,
		SocialBotVerify: userSocialModule.NewBotVerifyConfig(userSocialModule.BotVerifyConfigOptions{
			Token: cfg.UserSystem.SocialPlatformVerifyToken,
		}),
		TicketNotifications: ticketsModule.NotificationConfig{
			FrontendURL: cfg.UserSystem.FrontendURL,
			DetailPath:  "/tickets",
			DisplayName: cfg.UserSystem.SMTP.MailName,
		},
		AdminFrontendURL: cfg.UserSystem.FrontendURL,
		Story:            storyService,
		InheritVault:     inheritVault,
	})
	if resources.internalApp != nil {
		harukiAPI.RegisterIdentityRoutes(resources.internalApp, oauth2Module.LoginHookOptions{
			Store:       resources.identityStore,
			Token:       cfg.IDP.LoginHookToken,
			FrontendURL: cfg.UserSystem.FrontendURL,
		})
	}

	schedulerCtx, stopSchedulers := context.WithCancel(context.Background())
	waitAfdianScheduler := startAfdianSponsorSyncScheduler(schedulerCtx, resources.toolboxClient, afdianConfig, resources.logger)
	// The reaper follows the startup switch only: it keeps revoking unredeemed
	// approvals while the runtime switch is off.
	waitDeviceFlowReaper := oauth2Module.StartDeviceFlowReaper(schedulerCtx, oauth2Module.DeviceFlowReaperOptions{
		Config:      deviceFlowConfig,
		HydraConfig: hydraConfig,
		DBManager:   resources.databaseManager,
		Logger:      deviceFlowLogger,
	})
	waitInheritVaultReaper := inheritvault.StartReaper(schedulerCtx, inheritVault, inheritvault.ReaperInterval, inheritVaultLogger)
	waitAvatarCleanup := avatar.StartCleanup(schedulerCtx, resources.databaseManager.DB, userProfileConfig.AvatarSaveDir(), resources.logger)
	waitLogRetention := logretention.Start(schedulerCtx, resources.toolboxClient, cfg.LogRetention, resources.logger)
	waitIdentityStore := idp.StartMaintenance(schedulerCtx, resources.identityStore, resources.logger)
	waitStory := func() {}
	if storyService != nil {
		waitStory = storyService.Start(schedulerCtx)
	}
	figures := newStatsSources(resources, uploadFanout, application.backgroundTasks)
	waitStatsSampler := startStatsSampler(schedulerCtx, samplerInterval(cfg.Backend.ProfilingEnabled, cfg.Backend.ProfilingIntervalSeconds), figures, resources.logger)
	waitDiagnostics := newDiagnostics(cfg.Backend.DiagnosticsPort, runtimeConfig, figures, resources.logger).start(schedulerCtx)
	// Workers are owned by Application so Serve/Close always cancel and drain them
	// before any database resource is released.
	application.stopWorkers = func() {
		stopSchedulers()
		waitAfdianScheduler()
		waitDeviceFlowReaper()
		waitInheritVaultReaper()
		waitAvatarCleanup()
		waitLogRetention()
		waitIdentityStore()
		waitStory()
		waitStatsSampler()
		waitDiagnostics()
	}

	loadedRegions, failedRegions := suiteRestoreService.LoadStatus()
	if len(failedRegions) > 0 {
		resources.logger.Warnf("Suite restorer initialized with %d loaded region(s), %d failed region(s): %v", loadedRegions, len(failedRegions), failedRegions)
	} else {
		resources.logger.Infof("Suite restorer initialized with %d loaded region(s)", loadedRegions)
	}

	application.fiberApp = resources.fiberApp
	application.logger = resources.logger
	application.address = fmt.Sprintf("%s:%d", cfg.Backend.Host, cfg.Backend.Port)
	application.internalApp = resources.internalApp
	application.internalAddress = fmt.Sprintf("%s:%d", cfg.Backend.Host, cfg.Backend.InternalPort)
	application.serverType = "HTTP"
	application.listenConfig = fiber.ListenConfig{DisableStartupMessage: true}
	if cfg.Backend.SSL {
		application.serverType = "HTTPS"
		application.listenConfig.CertFile = cfg.Backend.SSLCert
		application.listenConfig.CertKeyFile = cfg.Backend.SSLKey
	}

	buildComplete = true
	return application, nil
}

// newUploadFanout returns the queues for what follows stored uploads. The
// shutdown gives up what is left in them once its time for draining is over.
func (a *Application) newUploadFanout() *harukiHandler.Fanout {
	fanout := harukiHandler.NewFanout()
	a.dropWaitingPushes = fanout.Close
	return fanout
}

// newInheritVaultStore loads the inherit vault master key. A missing or
// malformed key file, or one that does not open the stored keys, only disables
// inherit jobs and the vault (their endpoints answer 503); the rest of the
// backend starts normally, and what expires in the vault is still deleted. The
// key itself is never logged.
func newInheritVaultStore(cfg harukiConfig.Config, resources *applicationResources, logger *harukiLogger.Logger) *inheritvault.Store {
	var master *inheritvault.MasterKey
	if strings.TrimSpace(cfg.InheritVault.MasterKeyFile) == "" {
		logger.Warnf("Inherit vault disabled: inherit_vault.master_key_file is not set; inherit jobs are unavailable")
	} else if key, err := inheritvault.LoadMasterKeyFile(cfg.InheritVault.MasterKeyFile, cfg.InheritVault.MasterKeyVersion); err != nil {
		logger.Errorf("Inherit vault disabled: %v", err)
	} else {
		master = key
		logger.Infof("Inherit vault enabled with master key v%d", key.Version())
	}
	store := inheritvault.NewStore(resources.toolboxClient, resources.redisClient.Redis, master)
	if master == nil {
		return store
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	switch err := store.CheckMasterKey(ctx); {
	case errors.Is(err, inheritvault.ErrMasterKey):
		logger.Errorf("Inherit vault disabled: %v", err)
		return inheritvault.NewStore(resources.toolboxClient, resources.redisClient.Redis, nil)
	case err != nil:
		logger.Warnf("Could not check the inherit vault master key: %v", err)
	}
	return store
}

// newInternalUploadConfig loads internal_upload.token_sha256_file. An unset
// path leaves the endpoint unregistered; a missing or malformed file does the
// same and is logged, so the rest of the backend starts normally. The file's
// content is never logged.
func newInternalUploadConfig(cfg harukiConfig.Config, logger *harukiLogger.Logger) uploadModule.InternalUploadConfig {
	path := strings.TrimSpace(cfg.InternalUpload.TokenSHA256File)
	if path == "" {
		return uploadModule.InternalUploadConfig{}
	}
	internalUpload, err := uploadModule.LoadInternalUploadConfig(path)
	if err != nil {
		logger.Errorf("Internal upload disabled: %v", err)
		return uploadModule.InternalUploadConfig{}
	}
	logger.Infof("Internal upload enabled")
	return internalUpload
}

// newSessionHandler wires the session checks that every HTTP module shares.
func newSessionHandler(cfg harukiConfig.Config, redisClient *redis.Client, toolboxClient *dbManager.Client) *harukiAPIHelper.SessionHandler {
	sessionHandler := harukiAPIHelper.NewSessionHandler(redisClient, cfg.UserSystem.SessionSignToken)
	sessionHandler.ConfigureIdentityProvider(
		cfg.UserSystem.AuthProvider,
		cfg.UserSystem.KratosPublicURL,
		cfg.UserSystem.KratosAdminURL,
		cfg.UserSystem.KratosSessionHeader,
		cfg.UserSystem.KratosSessionCookie,
		cfg.UserSystem.KratosAutoLinkByEmail,
		cfg.UserSystem.KratosAutoProvisionUser,
		time.Duration(cfg.UserSystem.KratosRequestTimeout)*time.Second,
		toolboxClient,
	)
	sessionHandler.ConfigureAuthProxy(
		cfg.UserSystem.AuthProxyEnabled,
		cfg.UserSystem.AuthProxyTrustedHeader,
		cfg.UserSystem.AuthProxyTrustedValue,
		cfg.UserSystem.AuthProxySubjectHeader,
		cfg.UserSystem.AuthProxyNameHeader,
		cfg.UserSystem.AuthProxyEmailHeader,
		cfg.UserSystem.AuthProxyEmailVerifiedHeader,
		cfg.UserSystem.AuthProxyUserIDHeader,
	)
	sessionHandler.ConfigureAuthProxyPreviousTrustedValue(cfg.UserSystem.AuthProxyPreviousTrustedValue)
	sessionHandler.ConfigureAuthProxySessionHeader(cfg.UserSystem.AuthProxySessionHeader)
	sessionHandler.ConfigureTrustedBrowserOrigins(trustedBrowserOrigins(cfg)...)
	return sessionHandler
}

// warnAboutPreviousAuthProxySecret keeps a change of the proxy secret from
// stopping halfway: until the previous secret is gone from the configuration,
// whoever knows it can still act as any user.
func warnAboutPreviousAuthProxySecret(cfg harukiConfig.Config, logger *harukiLogger.Logger) {
	if cfg.UserSystem.AuthProxyEnabled && strings.TrimSpace(cfg.UserSystem.AuthProxyPreviousTrustedValue) != "" {
		logger.Warnf("The previous auth proxy secret is still accepted; clear user_system.auth_proxy_previous_trusted_value and its environment variable, AUTH_PROXY_PREVIOUS_TRUSTED_VALUE or OATHKEEPER_PREVIOUS_SHARED_SECRET, once the proxy sends the new one")
	}
}

// trustedBrowserOrigins lists the pages that may change state with the browser
// session. A page that may decide device authorizations has to get past the
// same check, so the origins of the device flow belong to them.
func trustedBrowserOrigins(cfg harukiConfig.Config) []string {
	origins := append([]string{cfg.UserSystem.FrontendURL}, cfg.UserSystem.TrustedBrowserOrigins...)
	if cfg.OAuth2.DeviceFlow.Enabled {
		origins = append(origins, cfg.OAuth2.DeviceFlow.AllowedOrigins...)
	}
	return origins
}

// newOAuth2DeviceFlowConfig turns oauth2.device_flow into the module's
// immutable configuration. An unparsable user_code_ttl only reaches here while
// the device flow is disabled (validation refuses it otherwise).
func newOAuth2DeviceFlowConfig(cfg harukiConfig.Config, logger *harukiLogger.Logger) oauth2Module.DeviceFlowConfig {
	flow := cfg.OAuth2.DeviceFlow
	ttl, _ := time.ParseDuration(strings.TrimSpace(flow.UserCodeTTL))
	seconds := func(value int) time.Duration { return time.Duration(value) * time.Second }
	return oauth2Module.NewDeviceFlowConfig(oauth2Module.DeviceFlowConfigOptions{
		Enabled:         flow.Enabled,
		ClientAllowlist: flow.ClientAllowlist,
		VerificationURL: deviceFlowVerificationURL(cfg),
		FrontendURL:     cfg.UserSystem.FrontendURL,
		HydraIssuerURL:  deviceFlowIssuerURL(cfg),
		AllowedOrigins:  flow.AllowedOrigins,
		UserCodeCharset: flow.UserCodeCharset,
		UserCodeLength:  flow.UserCodeLength,
		UserCodeTTL:     ttl,
		Timings: oauth2Module.DeviceFlowTimings{
			MinPollInterval:       seconds(flow.MinPollIntervalSeconds),
			ClaimTTL:              seconds(flow.ClaimTTLSeconds),
			ApproveLease:          seconds(flow.ApproveLeaseSeconds),
			ApprovalTimeout:       seconds(flow.ApprovalTimeoutSeconds),
			MinRemainingToApprove: seconds(flow.MinRemainingSecondsToApprove),
			MaxApproveAttempts:    flow.MaxApproveAttempts,
			RecordGrace:           seconds(flow.RecordGraceSeconds),
			ReaperInterval:        seconds(flow.ReaperIntervalSeconds),
			ReaperGrace:           seconds(flow.ReaperGraceSeconds),
		},
		Limits: oauth2Module.DeviceFlowLimits{
			AuthAttemptUnknownClientWarnPer10m: flow.Limits.AuthAttemptUnknownClientWarnPer10m,
			AuthAttemptClientWarnMultiplier:    flow.Limits.AuthAttemptClientWarnMultiplier,
			AuthIssuedGlobalPer10m:             flow.Limits.AuthIssuedGlobalPer10m,
			AuthIssuedPublicPer10m:             flow.Limits.AuthIssuedPublicPer10m,
			AuthIssuedConfidentialPer10m:       flow.Limits.AuthIssuedConfidentialPer10m,
			AuthIssuedClientDefaultPer10m:      flow.Limits.AuthIssuedClientDefaultPer10m,
			LookupUserPer10m:                   flow.Limits.LookupUserPer10m,
			LookupFailUserPer10m:               flow.Limits.LookupFailUserPer10m,
			LookupFailUserPerDay:               flow.Limits.LookupFailUserPerDay,
			LookupFailGlobalPer10m:             flow.Limits.LookupFailGlobalPer10m,
			DecisionUserPerDay:                 flow.Limits.DecisionUserPerDay,
			MaxSlowDown:                        flow.Limits.MaxSlowDown,
			MaxIntervalSeconds:                 flow.Limits.MaxIntervalSeconds,
		},
		Logger: logger,
	})
}

func newOAuth2LoginPolicy(cfg harukiConfig.Config, store *idp.Store) oauth2Module.LoginPolicy {
	policy := oauth2Module.LoginPolicy{
		EnforceFreshLogin: cfg.OAuth2.EnforceFreshLogin,
		RememberSession:   cfg.OAuth2.RememberLoginSession,
	}
	if cfg.OAuth2.LoginTransactions {
		policy.Transactions = &oauth2Module.LoginTransactions{
			Store:             store,
			KratosBrowserURL:  cfg.UserSystem.KratosBrowserURL,
			FrontendURL:       cfg.UserSystem.FrontendURL,
			FirstPartyClients: cfg.OAuth2.FirstPartyClients,
			LinkedLogout:      cfg.OAuth2.LinkedLogout,
		}
	}
	return policy
}

// newOAuth2InternalAPIConfig turns oauth2.internal_api into the module's
// configuration. validateOAuth2InternalAPIConfig has already refused an
// invalid section, so the error is always nil here.
func newOAuth2InternalAPIConfig(cfg harukiConfig.Config) oauth2Module.InternalAPIConfig {
	internalAPI, _ := oauth2Module.ParseInternalAPIConfig(internalAPISettings(cfg))
	return internalAPI
}

// newRecoveryHookConfig turns user_system.kratos_recovery_hook_token_sha256
// into the module's configuration. validateRecoveryHookConfig has already
// refused an invalid value.
func newRecoveryHookConfig(cfg harukiConfig.Config) userPasswordResetModule.HookConfig {
	hook, _ := userPasswordResetModule.ParseHookConfig(cfg.UserSystem.KratosRecoveryTokenSHA256)
	return hook
}

// newBotSecurityIngestConfig turns bot_security.ingest_token_sha256 into the
// module's configuration. validateBotSecurityConfig has already refused an
// invalid value, so the error is always nil here.
func newBotSecurityIngestConfig(cfg harukiConfig.Config) botSecurityModule.IngestConfig {
	ingest, _ := botSecurityModule.ParseIngestConfig(cfg.BotSecurity.IngestTokenSHA256)
	return ingest
}
