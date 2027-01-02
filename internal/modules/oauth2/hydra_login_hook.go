package oauth2

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/url"
	"strings"
	"time"

	platformAuthHeader "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/authheader"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/idp"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	json "encoding/json/v2"
	"github.com/gofiber/fiber/v3"
)

// Kratos calls this endpoint for every sign-in before it gives the browser a
// session, and refuses the sign-in when the answer is an error. The session that
// Kratos keeps is no log of sign-ins: it does not tell for which request the user
// signed in, nor when a second factor was used.

// LoginHookPath is the endpoint below the prefix of the identity routes.
const LoginHookPath = "/kratos/login"

// loginPagePath is the frontend's page for login challenges.
const loginPagePath = "/oauth2/login"

// kratosNoSession is the session ID of a sign-in that creates the session.
const kratosNoSession = "00000000-0000-0000-0000-000000000000"

// LoginHookOptions configures the endpoint. The zero value is off.
type LoginHookOptions struct {
	Store *idp.Store
	// Token is the bearer token Kratos sends.
	Token string
	// FrontendURL is the site whose login page a sign-in returns to.
	FrontendURL string
}

// kratosLogin is what external/kratos/hooks/login.jsonnet makes of a sign-in.
type kratosLogin struct {
	Type            string    `json:"type"`
	ReturnTo        string    `json:"return_to"`
	Method          string    `json:"method"`
	AssuranceLevel  string    `json:"aal"`
	SessionID       string    `json:"session"`
	AuthenticatedAt time.Time `json:"authenticated_at"`
	IdentityID      string    `json:"identity"`
}

func (l kratosLogin) valid() bool {
	return l.IdentityID != "" && l.SessionID != "" && !l.AuthenticatedAt.IsZero() &&
		(l.AssuranceLevel == idp.FirstFactor || l.AssuranceLevel == idp.SecondFactor)
}

// RegisterLoginHookRoute registers the endpoint on the router of the identity
// routes when a store and a token are configured.
func RegisterLoginHookRoute(router fiber.Router, options LoginHookOptions) {
	if options.Store == nil || options.Token == "" {
		return
	}
	router.Post(LoginHookPath, handleKratosLogin(options))
}

func handleKratosLogin(options LoginHookOptions) fiber.Handler {
	want := sha256.Sum256([]byte(options.Token))
	loginPage := loginPageURL(options.FrontendURL)
	return func(c fiber.Ctx) error {
		token, _ := platformAuthHeader.ExtractBearerToken(c.Get(fiber.HeaderAuthorization))
		if got := sha256.Sum256([]byte(token)); subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			harukiLogger.Warnf("Kratos login hook: a caller without the token was refused")
			return c.SendStatus(fiber.StatusUnauthorized)
		}
		var login kratosLogin
		if err := json.Unmarshal(c.Body(), &login); err != nil || !login.valid() {
			harukiLogger.Errorf("Kratos login hook: unexpected request body, is external/kratos/hooks up to date?")
			return c.SendStatus(fiber.StatusBadRequest)
		}
		if login.Type != "browser" {
			// The backend checks passwords through Kratos's API flows. They give
			// no browser a session, so nothing asks for them later.
			return c.SendStatus(fiber.StatusNoContent)
		}
		record := idp.Login{
			IdentityID:      login.IdentityID,
			SessionID:       login.SessionID,
			Method:          login.Method,
			AssuranceLevel:  login.AssuranceLevel,
			AuthenticatedAt: login.AuthenticatedAt,
		}
		if record.SessionID == kratosNoSession {
			record.SessionID = ""
		}
		if challenge := loginChallengeOf(login.ReturnTo, loginPage); challenge != "" {
			record.TransactionID = idp.TransactionID(challenge)
		}
		if err := options.Store.RecordLogin(c.Context(), record); err != nil {
			harukiLogger.Errorf("Kratos login hook: %v", err)
			return c.SendStatus(fiber.StatusServiceUnavailable)
		}
		return c.SendStatus(fiber.StatusNoContent)
	}
}

func loginPageURL(frontendURL string) string {
	return strings.TrimRight(strings.TrimSpace(frontendURL), "/") + loginPagePath
}

// loginChallengeOf returns the challenge in an address of the login page, and ""
// for every other address and for what is no challenge.
func loginChallengeOf(address, loginPage string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return ""
	}
	challenge := strings.TrimSpace(parsed.Query().Get("login_challenge"))
	parsed.RawQuery, parsed.Fragment = "", ""
	if len(challenge) > maxChallengeBytes || !isHydraChallenge(challenge) || !strings.EqualFold(strings.TrimRight(parsed.String(), "/"), loginPage) {
		return ""
	}
	return challenge
}
