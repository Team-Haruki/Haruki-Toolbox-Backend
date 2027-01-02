package ios

import (
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/uploadtrace"
)

func RegisterIOSRoutes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, endpoints EndpointConfig, traces *uploadtrace.Recorder) {
	for _, prefix := range []string{"/ios", "/api/ios"} {
		api := apiHelper.Router.Group(prefix)

		api.Get("/module/:upload_code/*", handleModuleGeneration(apiHelper, endpoints, traces))
		api.Get("/script/:upload_code/haruki-toolbox.js", handleScriptGeneration(apiHelper, endpoints, traces))
		api.Get("/script/proxy-notify.js", handleProxyNotifyScript())
	}
}
