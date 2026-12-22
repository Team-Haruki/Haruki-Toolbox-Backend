package upload

import (
	"context"
	"slices"
	"strings"

	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	apiHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/inheritvault"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	harukiDataHandler "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	harukiSekai "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekai"
	harukiHttp "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/http"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

// Dependencies contains the process-level collaborators consumed by upload.
// They are supplied by the composition root instead of being hidden on the
// compatibility RouterHelpers service locator.
type Dependencies struct {
	ValidateUploadIdentity    func(context.Context) error
	HarukiProxyV3ClientPolicy *harukiDataHandler.ClientPolicy
	DataSync                  harukiDataHandler.DataSyncConfig
	BackgroundTasks           harukiBackground.Runner
	// PushTasks runs what is pushed on after an upload; nil means
	// BackgroundTasks. The two differ inside a background task that runs its own
	// follow-up work inline: the pushes must not hold that task up.
	PushTasks               harukiBackground.Runner
	OAuth2WebhookAuthorizer harukiDataHandler.OAuth2WebhookAuthorizer
	HTTPClient              *harukiHttp.Client
	DataHandlerLogger       *harukiLogger.Logger
	BirthdaySubscription    harukiDataHandler.BirthdaySubscriptionConfig
	SuiteRestoreService     *harukiDataHandler.SuiteRestoreService
	ServerCryptor           harukiSekai.ServerCryptor
	// DocumentBudget bounds the memory of large uploads in progress; nil means
	// the default budget of the process.
	DocumentBudget *harukiDataHandler.DocumentBudget
	// Fanout queues what follows the stored uploads; nil means the default
	// queue of the process.
	Fanout *harukiDataHandler.Fanout
	Proxy  string
	// SekaiClient holds the game endpoints, headers and inherit signing
	// secrets used by inherit jobs.
	SekaiClient harukiConfig.SekaiClientConfig
	// InheritPacing sets the pauses between game API calls of an inherit;
	// unset fields keep the defaults.
	InheritPacing harukiSekai.InheritPacing
	// InheritCaptchaServiceURL is the WebSocket base of the JP inherit-captcha
	// service the captcha socket is proxied to; empty leaves JP jobs without
	// a way to solve the CAPTCHA.
	InheritCaptchaServiceURL string
	InheritWAFSolverURL      string
	InheritWAFSolverKey      string
	// HydraConfig gates the delegated OAuth2 upload route. When nil that route
	// is not registered at all, so a deployment without Hydra simply does not
	// expose it.
	HydraConfig *harukiOAuth2.HydraConfig
	// OAuth2ClientActiveChecker rejects a token whose client has been disabled.
	// Supplied by the composition root, like OAuth2WebhookAuthorizer, because
	// resolving it lives in the oauth2 module. It is NOT optional: a token
	// outlives the client that minted it, so skipping this check would let a
	// disabled integration keep writing.
	OAuth2ClientActiveChecker harukiOAuth2.ClientActiveChecker
	// InheritVault stores what inherit jobs hand back to the owner. When it
	// has no master key the inherit job and vault endpoints answer 503.
	InheritVault *inheritvault.Store
	// InternalUpload gates the internal upload endpoint; its zero value
	// leaves the route unregistered.
	InternalUpload InternalUploadConfig
}

// gameDataPathPrefixes are the routes whose request body is a whole game
// document, a chunk of one, or a game request passed on: iOS scripts choose
// their chunk size, up to 10 MiB. No other route takes a large body.
var gameDataPathPrefixes = []string{
	"/api/manual/",
	"/api/oauth2/game-data/",
	"/harukiproxy/", "/api/harukiproxy/",
	"/ios/script/", "/api/ios/script/",
	"/ios/proxy/", "/api/ios/proxy/",
	"/internal/upload/",
}

// TakesGameData reports whether a lowercase POST or PUT path takes game data as
// its body. The server allows such a request the upload body limit.
func TakesGameData(path string) bool {
	return slices.ContainsFunc(gameDataPathPrefixes, func(prefix string) bool { return strings.HasPrefix(path, prefix) })
}

func RegisterUploadRoutes(apiHelper *apiHelper.HarukiToolboxRouterHelpers, dependencies Dependencies) {
	registerInheritRoutes(apiHelper, dependencies)
	registerIOSUploadRoutes(apiHelper, dependencies)
	registerHarukiProxyRoutes(apiHelper, dependencies)
	registerManualUploadRoutes(apiHelper, dependencies)
	registerOAuth2UploadRoutes(apiHelper, dependencies)
	registerInternalUploadRoutes(apiHelper, dependencies)
}
