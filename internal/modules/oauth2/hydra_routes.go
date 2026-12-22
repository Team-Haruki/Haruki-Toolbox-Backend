package oauth2

import (
	userCoreModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usercore"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"

	"github.com/gofiber/fiber/v3"
)

func registerHydraOAuth2Routes(apiHelper *harukiAPIHelper.HarukiToolboxRouterHelpers, hydraConfig *harukiOAuth2.HydraConfig, deviceFlow DeviceFlowConfig, login LoginPolicy) {
	authenticatedUser := func(handler fiber.Handler) (any, []any) {
		routeHandler, routeRest := userCoreModule.RouteHandlerParts(userCoreModule.RequireAuthenticatedUser(apiHelper), handler)
		return routeHandler, routeRest
	}

	apiHelper.Router.Get("/api/oauth2/authorize", handleHydraAuthorizeRedirect(hydraConfig))
	// Device routes are registered unconditionally; the handlers apply the
	// startup and runtime switches.
	deviceFlowStore := newDeviceFlowStore(apiHelper.DBManager)
	apiHelper.Router.Post("/api/oauth2/device/auth", handleHydraDeviceAuthorization(hydraConfig, deviceFlow, deviceFlowStore))
	tokenHandler := handleHydraTokenEndpoint(apiHelper, hydraConfig, deviceFlow, deviceFlowStore)
	apiHelper.Router.Post("/api/oauth2/token", tokenHandler)
	apiHelper.Router.Post("/oauth2/token", tokenHandler)
	apiHelper.Router.Post("/api/oauth2/revoke", handleHydraPublicProxy(hydraConfig, "/oauth2/revoke"))
	// Browser device decisions: signed-in users only, behind the same session
	// guard as consent, after the endpoints' own request rules; the handlers
	// never answer 401 themselves.
	deviceBrowser := newDeviceBrowserHandlers(apiHelper, hydraConfig, deviceFlow, deviceFlowStore)
	for path, handler := range map[string]fiber.Handler{
		"/api/oauth2/device/lookup":  deviceBrowser.handleDeviceLookup,
		"/api/oauth2/device/approve": deviceBrowser.handleDeviceApprove,
		"/api/oauth2/device/deny":    deviceBrowser.handleDeviceDeny,
	} {
		first, rest := authenticatedUser(handler)
		apiHelper.Router.Post(path, deviceBrowser.checkRequest, append([]any{first}, rest...)...)
	}

	freshness := loginFreshness{apiHelper: apiHelper, enforce: login.EnforceFreshLogin}
	getLogin, acceptLogin := handleHydraGetLoginRequest(hydraConfig, freshness), handleHydraAcceptLogin(hydraConfig, freshness, login.RememberSession)
	transactions := newLoginTransactions(hydraConfig, apiHelper.SessionHandler, login)
	if transactions != nil {
		getLogin, acceptLogin = transactions.handleGet, transactions.handleAccept
	}
	apiHelper.Router.Get("/api/oauth2/login", getLogin)
	loginAcceptHandler, loginAcceptRest := authenticatedUser(acceptLogin)
	apiHelper.Router.Post("/api/oauth2/login/accept", loginAcceptHandler, loginAcceptRest...)
	loginRejectHandler, loginRejectRest := authenticatedUser(handleHydraRejectLogin(hydraConfig, transactions))
	apiHelper.Router.Post("/api/oauth2/login/reject", loginRejectHandler, loginRejectRest...)

	// Anonymous, unlike consent: see the comment on handleHydraGetLogoutRequest.
	// A user arriving here is on their way out and may no longer have a session.
	logoutLimit := limitLogoutRequests(apiHelper)
	getLogout, acceptLogout := handleHydraGetLogoutRequest(hydraConfig), handleHydraAcceptLogout(hydraConfig)
	if transactions != nil && login.Transactions.LinkedLogout {
		getLogout, acceptLogout = transactions.handleGetLogout, transactions.handleAcceptLogout
	}
	apiHelper.Router.Get(LogoutPath, logoutLimit, getLogout)
	apiHelper.Router.Post(LogoutPath+"/accept", logoutLimit, acceptLogout)
	apiHelper.Router.Post(LogoutPath+"/reject", logoutLimit, handleHydraRejectLogout(hydraConfig))

	firstParty := newFirstPartyClients(hydraConfig, login)
	consentHandler, consentRest := authenticatedUser(handleHydraGetConsentRequest(hydraConfig, firstParty))
	apiHelper.Router.Get("/api/oauth2/consent", consentHandler, consentRest...)
	consentAcceptHandler, consentAcceptRest := authenticatedUser(handleHydraAcceptConsent(apiHelper, hydraConfig, firstParty))
	apiHelper.Router.Post("/api/oauth2/consent/accept", consentAcceptHandler, consentAcceptRest...)
	consentRejectHandler, consentRejectRest := authenticatedUser(handleHydraRejectConsent(hydraConfig))
	apiHelper.Router.Post("/api/oauth2/consent/reject", consentRejectHandler, consentRejectRest...)

	// Legacy frontend compatibility.
	legacyConsentHandler, legacyConsentRest := authenticatedUser(handleHydraLegacyConsentDecision(apiHelper, hydraConfig, firstParty))
	apiHelper.Router.Post("/api/oauth2/authorize/consent", legacyConsentHandler, legacyConsentRest...)
}
