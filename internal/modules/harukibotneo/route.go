package harukibotneo

import (
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
)

// Apps are the settings for registering the apps of official QQ bots.
type Apps struct {
	// Enabled is a switch of its own: owners must be able to register an app
	// while no new bots are accepted.
	Enabled bool
	// EgressIP is the public address from which the backend asks the QQ platform.
	EgressIP string
}

// RegisterHarukiBotNeoRoutes registers the routes for the owners of bots.
func RegisterHarukiBotNeoRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, settings Apps) {
	botAPI := apiHelper.Router.Group("/api/haruki-bot-neo")

	botAPI.Get("/status", handleGetStatus(apiHelper, settings.Enabled))

	verifySession := apiHelper.SessionHandler.VerifySessionToken
	checkNotBanned := usercore.CheckUserNotBanned(apiHelper)
	botAPI.Post("/send-mail", verifySession, checkNotBanned, handleSendMail(apiHelper, settings.Enabled))
	botAPI.Post("/register", verifySession, checkNotBanned, handleRegister(apiHelper))

	apps := &appHandlers{api: apiHelper, platform: newQQPlatform(), settings: settings}
	botAPI.Post("/verify", verifySession, checkNotBanned, apps.proveOwner)
	botAPI.Get("/apps", verifySession, checkNotBanned, apps.list)
	botAPI.Post("/apps", verifySession, checkNotBanned, apps.register)
}
