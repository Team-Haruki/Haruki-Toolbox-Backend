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
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/uploadtrace"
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
	// Traces notes that a request with data of a user came in; nil notes nothing.
	Traces *uploadtrace.Recorder
}

// gameDataRoutes are the POST routes whose request body is a whole game document.
// They include the retired version 2 of harukiproxy: its clients still send a
// document and must see the 410 that tells them to update, not a 413.
var gameDataRoutes = []string{
	"/api/manual/:server/:user_id/:data_type/upload",
	"/api/oauth2/game-data/:server/:data_type/:user_id",
	"/harukiproxy/:server/:user_id/:data_type/upload",
	"/api/harukiproxy/:server/:user_id/:data_type/upload",
	"/harukiproxy/v3/:server/:user_id/:data_type/upload",
	"/api/harukiproxy/v3/:server/:user_id/:data_type/upload",
	InternalUploadPath,
}

// scriptChunkRoutes take a document in chunks. Scripts and modules are generated
// for a chunk size of at most 10 MiB, see the chunk parameter of modules/ios.
var scriptChunkRoutes = []string{
	"/ios/script/upload",
	"/api/ios/script/upload",
	"/ios/script/:upload_code/upload",
	"/api/ios/script/:upload_code/upload",
}

const scriptChunkBodyLimit = 12 << 20

// GameDataBodyLimit is what the server lets a request with a lowercase POST path
// send, when its route takes game data; documentLimit is the limit of a whole
// document. It reports false for every other path, also one that only looks like
// an upload route: the body is in memory before routing and login checks.
func GameDataBodyLimit(path string, documentLimit int) (int, bool) {
	matches := func(route string) bool { return matchesRoute(route, path) }
	if slices.ContainsFunc(gameDataRoutes, matches) {
		return documentLimit, true
	}
	if slices.ContainsFunc(scriptChunkRoutes, matches) {
		return min(scriptChunkBodyLimit, documentLimit), true
	}
	return 0, false
}

// matchesRoute compares a path with a route pattern of whole-segment parameters.
func matchesRoute(route, path string) bool {
	for {
		want, moreRoute, _ := strings.Cut(route, "/")
		got, morePath, _ := strings.Cut(path, "/")
		if strings.HasPrefix(want, ":") && got == "" || !strings.HasPrefix(want, ":") && want != got {
			return false
		}
		if moreRoute == "" || morePath == "" {
			return moreRoute == morePath
		}
		route, path = moreRoute, morePath
	}
}

func RegisterUploadRoutes(apiHelper *apiHelper.HarukiToolboxRouterHelpers, dependencies Dependencies) {
	registerInheritRoutes(apiHelper, dependencies)
	registerIOSUploadRoutes(apiHelper, dependencies)
	registerHarukiProxyRoutes(apiHelper, dependencies)
	registerManualUploadRoutes(apiHelper, dependencies)
	registerOAuth2UploadRoutes(apiHelper, dependencies)
	registerInternalUploadRoutes(apiHelper, dependencies)
}
