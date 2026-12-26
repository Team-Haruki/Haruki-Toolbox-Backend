package harukibotneo

import (
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
)

// RegisterHarukiBotNeoRoutes registers the routes for the owners of bots.
// egressIP is the public address from which the backend asks the QQ platform.
func RegisterHarukiBotNeoRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, egressIP string) {
	botAPI := apiHelper.Router.Group("/api/haruki-bot-neo")

	botAPI.Get("/status", handleGetStatus(apiHelper))

	verifySession := apiHelper.SessionHandler.VerifySessionToken
	checkNotBanned := usercore.CheckUserNotBanned(apiHelper)
	botAPI.Post("/send-mail", verifySession, checkNotBanned, handleSendMail(apiHelper))
	botAPI.Post("/register", verifySession, checkNotBanned, handleRegister(apiHelper))

	apps := &appHandlers{api: apiHelper, platform: newQQPlatform(), egressIP: egressIP}
	botAPI.Post("/verify", verifySession, checkNotBanned, apps.proveOwner)
	botAPI.Get("/apps", verifySession, checkNotBanned, apps.list)
	botAPI.Post("/apps", verifySession, checkNotBanned, apps.register)
}
