package api

import (
	"context"
	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	adminModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admin"
	adminAgentModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/adminagent"
	adminContentModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincontent"
	adminCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admincore"
	adminGameBindingsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admingamebindings"
	adminOAuthModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/adminoauth"
	adminRiskModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/adminrisk"
	adminSponsorModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/adminsponsor"
	adminStatsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/adminstats"
	adminSyslogModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/adminsyslog"
	adminTicketsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/admintickets"
	adminUsersModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/adminusers"
	botSecurityModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/botsecurity"
	harukiBotNeoModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/harukibotneo"
	imagesModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/images"
	iosModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/ios"
	miscModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/misc"
	oauth2Module "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/oauth2"
	publicModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/public"
	sponsorModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/sponsor"
	storyModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/story"
	subscriptionModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/subscription"
	ticketsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/tickets"
	uploadModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/upload"
	userModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/user"
	userActivityModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/useractivity"
	userAuthModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userauth"
	userAuthorizeSocialModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userauthorizesocial"
	userGameBindingsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usergamebindings"
	userInfoModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userinfo"
	userOAuthModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/useroauth"
	userPasswordResetModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userpasswordreset"
	userPlaylistsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userplaylists"
	userPrivateAPIModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userprivateapi"
	userProfileModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/userprofile"
	userSocialModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usersocial"
	userSponsorModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usersponsor"
	userTicketsModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usertickets"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	platformAuthHeader "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/authheader"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/inheritvault"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	harukiHandler "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/uploadtrace"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	harukiCloudflare "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/cloudflare"
	harukiSekai "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"
	harukiHttp "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/http"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

type TurnstileVerifier interface {
	Verify(ctx context.Context, response, remoteIP string) (*harukiCloudflare.TurnstileResponse, error)
}

// Dependencies contains process-level collaborators that are explicitly routed
// to the modules that consume them. Keep this structure narrow; database and
// session access remain on the compatibility helper during their own migrations.
type Dependencies struct {
	SponsorFrames             *userSponsorModule.Catalog
	HarukiProxyV3ClientPolicy *harukiHandler.ClientPolicy
	DataSync                  harukiHandler.DataSyncConfig
	BackgroundTasks           harukiBackground.Runner
	TurnstileVerifier         TurnstileVerifier
	UserDataBuilder           harukiAPIHelper.UserDataBuilder
	AfdianConfig              sponsorModule.AfdianConfig
	AfdianOAuth               userSponsorModule.OAuthConfig
	MiscAssets                miscModule.AssetsConfig
	TicketNotifications       ticketsModule.NotificationConfig
	HydraConfig               *harukiOAuth2.HydraConfig
	AdminFrontendURL          string
	// OAuth2DeviceFlow is the startup device-flow configuration; RegisterRoutes
	// adds the runtime switch to it.
	OAuth2DeviceFlow  oauth2Module.DeviceFlowConfig
	OAuth2InternalAPI oauth2Module.InternalAPIConfig
	OAuth2Login       oauth2Module.LoginPolicy
	// RecoveryHook gates the endpoint that Kratos asks about a recovery.
	RecoveryHook userPasswordResetModule.HookConfig
	// BotSecurityIngest gates POST /internal/bot-security/alerts.
	BotSecurityIngest botSecurityModule.IngestConfig
	// AdminAgent gates everything of the support agent.
	AdminAgent adminAgentModule.Config
	// BindingCheckToken gates the binding check of Event Tracker.
	BindingCheckToken platformAuthHeader.TokenHash
	// InternalUpload gates the internal upload endpoint.
	InternalUpload           uploadModule.InternalUploadConfig
	IOSEndpoints             iosModule.EndpointConfig
	OAuth2AvatarBaseURL      string
	Images                   imagesModule.Config
	UserProfileConfig        userProfileModule.Config
	SocialBotVerify          userSocialModule.BotVerifyConfig
	UploadHTTPClient         *harukiHttp.Client
	UploadLogger             *harukiLogger.Logger
	BirthdaySubscription     harukiHandler.BirthdaySubscriptionConfig
	SuiteRestoreService      *harukiHandler.SuiteRestoreService
	ServerCryptor            harukiSekai.ServerCryptor
	UploadDocumentBudget     *harukiHandler.DocumentBudget
	UploadFanout             *harukiHandler.Fanout
	UploadProxy              string
	InheritPacing            harukiSekai.InheritPacing
	SekaiClient              harukiConfig.SekaiClientConfig
	InheritCaptchaServiceURL string
	InheritWAFSolverURL      string
	InheritWAFSolverKey      string
	// Story is nil when story.enabled is false.
	Story *storyModule.Service
	// InheritVault is unavailable (not nil) when no master key is loaded.
	InheritVault *inheritvault.Store
}

func RegisterRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, dependencies Dependencies) {
	miscModule.RegisterMiscRoutes(apiHelper, dependencies.MiscAssets, dependencies.SuiteRestoreService)
	imagesModule.RegisterRoutes(apiHelper, dependencies.Images)
	sponsorModule.RegisterSponsorRoutes(apiHelper, dependencies.AfdianConfig)
	registerAdminRoutes(apiHelper, dependencies)
	registerAgentRoutes(apiHelper, dependencies)
	registerUserRoutes(apiHelper, dependencies)
	harukiBotNeoModule.RegisterHarukiBotNeoRoutes(apiHelper)
	publicModule.RegisterPublicRoutes(apiHelper)
	storyModule.RegisterRoutes(apiHelper, dependencies.Story)
	subscriptionModule.RegisterSubscriptionRoutes(apiHelper)
	uploadTraces := uploadtrace.NewRecorder(apiHelper.DBManager.DB, dependencies.BackgroundTasks)
	uploadModule.RegisterUploadRoutes(apiHelper, uploadModule.Dependencies{
		HarukiProxyV3ClientPolicy: dependencies.HarukiProxyV3ClientPolicy,
		BackgroundTasks:           dependencies.BackgroundTasks,
		OAuth2WebhookAuthorizer:   oauth2Module.WebhookAuthorizer{HydraConfig: dependencies.HydraConfig},
		HydraConfig:               dependencies.HydraConfig,
		OAuth2ClientActiveChecker: oauth2Module.HydraClientActiveChecker(dependencies.HydraConfig),
		HTTPClient:                dependencies.UploadHTTPClient,
		DataHandlerLogger:         dependencies.UploadLogger,
		BirthdaySubscription:      dependencies.BirthdaySubscription,
		SuiteRestoreService:       dependencies.SuiteRestoreService,
		DataSync:                  dependencies.DataSync,
		ServerCryptor:             dependencies.ServerCryptor,
		DocumentBudget:            dependencies.UploadDocumentBudget,
		Fanout:                    dependencies.UploadFanout,
		Proxy:                     dependencies.UploadProxy,
		InheritPacing:             dependencies.InheritPacing,
		InheritVault:              dependencies.InheritVault,
		SekaiClient:               dependencies.SekaiClient,
		InheritCaptchaServiceURL:  dependencies.InheritCaptchaServiceURL,
		InheritWAFSolverURL:       dependencies.InheritWAFSolverURL,
		InheritWAFSolverKey:       dependencies.InheritWAFSolverKey,
		// Registered only when internal_upload.token_sha256_file is loaded.
		InternalUpload: dependencies.InternalUpload,
		Traces:         uploadTraces,
	})
	iosModule.RegisterIOSRoutes(apiHelper, dependencies.IOSEndpoints, uploadTraces)
	oauth2Module.RegisterOAuth2Routes(apiHelper, oauth2Module.RouteOptions{
		HydraConfig:   dependencies.HydraConfig,
		AvatarBaseURL: dependencies.OAuth2AvatarBaseURL,
		DeviceFlow:    dependencies.OAuth2DeviceFlow.WithRuntimeGate(oauth2DeviceFlowRuntimeGate(apiHelper)),
		Login:         dependencies.OAuth2Login,
	})
	// Registered only when oauth2.internal_api.token_sha256 is set.
	oauth2Module.RegisterOAuth2InternalRoutes(apiHelper, oauth2Module.InternalRouteOptions{
		HydraConfig: dependencies.HydraConfig,
		Config:      dependencies.OAuth2InternalAPI,
	})
	// Registered only when user_system.kratos_recovery_hook_token_sha256 is set.
	userPasswordResetModule.RegisterRecoveryHookRoutes(apiHelper, dependencies.RecoveryHook)
	// Registered only when bot_security.ingest_token_sha256 is set.
	botSecurityModule.RegisterIngestRoutes(apiHelper, botSecurityModule.IngestRouteOptions{
		Config: dependencies.BotSecurityIngest,
	})
	// Registered only when event_tracker.binding_check_token_sha256 is set.
	userGameBindingsModule.RegisterBindingCheckRoute(apiHelper, userGameBindingsModule.BindingCheckRouteOptions{
		Token: dependencies.BindingCheckToken,
	})
}

// oauth2DeviceFlowRuntimeGate reads the runtime switch oauth2DeviceFlowEnabled.
// A missing field is off; a snapshot that cannot be read is an error, which the
// device endpoints answer with 503.
func oauth2DeviceFlowRuntimeGate(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers) oauth2Module.DeviceFlowRuntimeGate {
	return func(ctx context.Context) (bool, error) {
		snapshot, err := apiHelper.CurrentRuntimeConfig(ctx)
		if err != nil {
			return false, err
		}
		return snapshot.OAuth2DeviceFlowSwitchOn(), nil
	}
}

func registerAdminRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, dependencies Dependencies) {
	adminGroup := adminCoreModule.AdminRootGroup(apiHelper)
	adminGroup.Use(adminCoreModule.RequireTrustedBrowserOrigin(dependencies.AdminFrontendURL))
	requireReauth := adminModule.RequireRecentAdminReauth(apiHelper)
	adminModule.RegisterAdminRoutes(apiHelper, adminGroup)
	adminUsersModule.RegisterAdminUserRoutes(apiHelper, adminGroup, dependencies.HydraConfig, dependencies.UserDataBuilder, requireReauth, dependencies.UserProfileConfig.AvatarSaveDir())
	adminContentModule.RegisterAdminContentRoutes(apiHelper, adminGroup)
	adminGameBindingsModule.RegisterAdminGlobalGameAccountBindingRoutes(apiHelper, adminGroup, requireReauth)
	adminOAuthModule.RegisterAdminOAuthClientRoutes(apiHelper, adminGroup, dependencies.HydraConfig, requireReauth)
	adminRiskModule.RegisterAdminRiskRoutes(apiHelper, adminGroup)
	adminSponsorModule.RegisterAdminSponsorRoutes(apiHelper, adminGroup, dependencies.AfdianConfig)
	adminSyslogModule.RegisterAdminSystemLogRoutes(apiHelper, adminGroup)
	adminStatsModule.RegisterAdminStatisticsRoutes(apiHelper, adminGroup)
	adminTicketsModule.RegisterAdminTicketRoutes(apiHelper, adminGroup, dependencies.TicketNotifications)
	botSecurityModule.RegisterAdminRoutes(apiHelper, adminGroup, botSecurityModule.AdminRouteOptions{})
	storyModule.RegisterAdminRoutes(apiHelper, adminGroup, dependencies.Story)
	// Registered only when admin_agent.enabled is set.
	adminAgentModule.RegisterAdminRoutes(apiHelper, adminGroup, dependencies.AdminAgent, requireReauth)
}

// registerAgentRoutes registers what a support agent reaches with a token of its
// own: nothing below /api/admin takes one. Registered only when
// admin_agent.enabled is set.
func registerAgentRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, dependencies Dependencies) {
	tickets := ticketsModule.NewService(apiHelper.DBManager.DB, nil)
	adminAgentModule.RegisterAgentRoutes(apiHelper, dependencies.AdminAgent, tickets, ticketsModule.NewAdminReplies(tickets, apiHelper.SMTPClient, dependencies.TicketNotifications))
}

func registerUserRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, dependencies Dependencies) {
	userSponsorModule.RegisterRoutes(apiHelper, dependencies.AfdianOAuth, dependencies.AfdianConfig, dependencies.SponsorFrames)
	userModule.RegisterUserRoutes(apiHelper)
	userInfoModule.RegisterUserInfoRoutes(apiHelper, dependencies.UserDataBuilder)
	userPrivateAPIModule.RegisterUserPrivateAPIRoutes(apiHelper)
	userAuthModule.RegisterUserAuthRoutes(apiHelper)
	userPasswordResetModule.RegisterUserResetPasswordRoutes(apiHelper, dependencies.TurnstileVerifier)
	userProfileModule.RegisterUserProfileRoutes(apiHelper, dependencies.UserProfileConfig)
	userOAuthModule.RegisterUserOAuthAuthorizationRoutes(apiHelper, dependencies.HydraConfig)
	userAuthorizeSocialModule.RegisterUserAuthorizeSocialRoutes(apiHelper)
	userSocialModule.RegisterUserSocialRoutes(apiHelper, dependencies.TurnstileVerifier, dependencies.SocialBotVerify)
	userGameBindingsModule.RegisterUserGameAccountBindingRoutes(apiHelper)
	userActivityModule.RegisterUserActivityLogRoutes(apiHelper)
	userTicketsModule.RegisterUserTicketRoutes(apiHelper, dependencies.TicketNotifications)
	userPlaylistsModule.RegisterUserPlaylistRoutes(apiHelper)
}
