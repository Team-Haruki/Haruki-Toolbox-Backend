//go:build hydra_live

// Live check of the Hydra login behaviour that LoginPolicy works around, on the
// Hydra of external/hydra/it/docker-compose.device-it.yml:
//
//	go test -tags hydra_live -count=1 -run TestHydraLoginLive -v ./internal/modules/oauth2
package oauth2

import (
	"cmp"
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	harukiOAuth2 "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"

	json "encoding/json/v2"
	"github.com/gofiber/fiber/v3"
)

type hydraLoginLive struct {
	t        *testing.T
	issuer   string
	config   *harukiOAuth2.HydraConfig
	browser  *http.Client
	app      *fiber.App
	clientID string
	subject  string
}

// issuerTransport sends requests for the https issuer to Hydra's plain-HTTP
// port, so that the cookie jar treats Hydra's Secure cookies as a browser does.
type issuerTransport struct{ issuer, public *url.URL }

func (tr issuerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host == tr.issuer.Host {
		req = req.Clone(req.Context())
		req.Host = tr.issuer.Host
		req.URL.Scheme, req.URL.Host = tr.public.Scheme, tr.public.Host
	}
	return http.DefaultTransport.RoundTrip(req)
}

const (
	liveLoginRedirect  = "https://portal.haruki-it.test/callback"
	liveLogoutRedirect = "https://portal.haruki-it.test/bye"
)

func newHydraLoginLive(t *testing.T, remember bool) *hydraLoginLive {
	t.Helper()
	withdrawals, _ := testRedisServer(t)
	env := func(name, fallback string) string { return cmp.Or(strings.TrimSpace(os.Getenv(name)), fallback) }
	issuer := env("HYDRA_IT_ISSUER_URL", "https://toolbox-api.haruki-it.test")
	public := env("HYDRA_IT_PUBLIC_URL", "http://127.0.0.1:14444")
	live := &hydraLoginLive{t: t, issuer: issuer, subject: "kratos-1"}
	live.config = harukiOAuth2.NewHydraConfig(harukiOAuth2.HydraConfigOptions{
		Provider: "hydra", AdminURL: env("HYDRA_IT_ADMIN_URL", "http://127.0.0.1:14445"), PublicURL: public, RequestTimeout: 10 * time.Second,
		Withdrawals: withdrawals,
	})
	issuerURL, err := url.Parse(issuer)
	if err != nil {
		t.Fatal(err)
	}
	publicURL, err := url.Parse(public)
	if err != nil {
		t.Fatal(err)
	}
	jar, _ := cookiejar.New(nil)
	live.browser = &http.Client{
		Jar:           jar,
		Transport:     issuerTransport{issuerURL, publicURL},
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	raw, err := sendHydraAdminRequest(t.Context(), live.config, http.MethodPost, "/admin/clients", nil, map[string]any{
		"client_name": "login live test", "client_secret": "live-secret-not-for-production", "scope": "openid",
		"grant_types": []string{"authorization_code"}, "response_types": []string{"code"},
		"redirect_uris": []string{liveLoginRedirect}, "post_logout_redirect_uris": []string{liveLogoutRedirect},
		"token_endpoint_auth_method": "client_secret_post",
	})
	if err != nil {
		t.Fatalf("Hydra is not reachable: %v", err)
	}
	var created struct {
		ClientID string `json:"client_id"`
	}
	if err := json.Unmarshal(raw, &created); err != nil {
		t.Fatal(err)
	}
	live.clientID = created.ClientID
	t.Cleanup(func() {
		_, _ = sendHydraAdminRequest(context.Background(), live.config, http.MethodDelete, "/admin/clients/"+created.ClientID, nil, nil)
	})
	live.app = fiber.New()
	live.app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "u-1")
		c.Locals("identityID", live.subject)
		return c.Next()
	})
	live.app.Post("/accept", handleHydraAcceptLogin(live.config, loginFreshness{}, remember))
	return live
}

// follow opens a URL and returns where Hydra redirects to.
func (live *hydraLoginLive) follow(target string) *url.URL {
	live.t.Helper()
	resp, err := live.browser.Get(target)
	if err != nil {
		live.t.Fatal(err)
	}
	defer resp.Body.Close()
	location, err := resp.Location()
	if err != nil {
		body, _ := io.ReadAll(resp.Body)
		live.t.Fatalf("status %d without a redirect: %s", resp.StatusCode, body)
	}
	return location
}

func (live *hydraLoginLive) authorizeURL(extra string) string {
	return live.issuer + "/oauth2/auth?" + url.Values{
		"client_id": {live.clientID}, "response_type": {"code"}, "scope": {"openid"},
		"redirect_uri": {liveLoginRedirect}, "state": {"state-12345678"}, "nonce": {"nonce-12345678"},
	}.Encode() + extra
}

func (live *hydraLoginLive) start(target string) (challenge string, request *hydraLoginRequestResponse) {
	live.t.Helper()
	challenge = live.follow(target).Query().Get("login_challenge")
	request, err := getHydraLoginRequest(live.t.Context(), live.config, challenge)
	if err != nil {
		live.t.Fatal(err)
	}
	return challenge, request
}

func (live *hydraLoginLive) accept(challenge string) string {
	live.t.Helper()
	resp := doGenericOAuth2Request(live.t, live.app, http.MethodPost, "/accept", `{"loginChallenge":"`+challenge+`"}`)
	defer resp.Body.Close()
	var answer struct {
		UpdatedData hydraRedirectResponse `json:"updatedData"`
	}
	if err := json.UnmarshalRead(resp.Body, &answer); err != nil || answer.UpdatedData.RedirectTo == "" {
		live.t.Fatalf("accept: status %d, %v", resp.StatusCode, err)
	}
	return answer.UpdatedData.RedirectTo
}

// signIn runs the whole code flow and returns the ID token.
func (live *hydraLoginLive) signIn() string {
	live.t.Helper()
	challenge, _ := live.start(live.authorizeURL(""))
	consent := live.follow(live.accept(challenge)).Query().Get("consent_challenge")
	redirect, err := sendHydraAdminJSON(live.t.Context(), live.config, http.MethodPut, "/admin/oauth2/auth/requests/consent/accept",
		url.Values{"consent_challenge": {consent}}, map[string]any{"grant_scope": []string{"openid"}})
	if err != nil {
		live.t.Fatal(err)
	}
	resp, err := live.browser.PostForm(live.issuer+"/oauth2/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {live.follow(redirect.RedirectTo).Query().Get("code")},
		"redirect_uri": {liveLoginRedirect}, "client_id": {live.clientID}, "client_secret": {"live-secret-not-for-production"},
	})
	if err != nil {
		live.t.Fatal(err)
	}
	defer resp.Body.Close()
	var tokens struct {
		IDToken string `json:"id_token"`
	}
	if err := json.UnmarshalRead(resp.Body, &tokens); err != nil || tokens.IDToken == "" {
		live.t.Fatalf("token: status %d, %v", resp.StatusCode, err)
	}
	return tokens.IDToken
}

func (live *hydraLoginLive) logout(idToken string) *url.URL {
	return live.follow(live.issuer + "/oauth2/sessions/logout?" + url.Values{
		"id_token_hint": {idToken}, "post_logout_redirect_uri": {liveLogoutRedirect}, "state": {"bye"},
	}.Encode())
}

func TestHydraLoginLive(t *testing.T) {
	t.Run("LogoutPageNeedsARememberedLogin", func(t *testing.T) {
		forgotten := newHydraLoginLive(t, false)
		if to := forgotten.logout(forgotten.signIn()); !strings.HasPrefix(to.String(), liveLogoutRedirect) {
			t.Errorf("a login that was not remembered reaches %s; RememberSession may not be needed any more", to)
		}
		remembered := newHydraLoginLive(t, true)
		idToken := remembered.signIn()
		challenge := remembered.logout(idToken).Query().Get("logout_challenge")
		if challenge == "" {
			t.Fatal("no logout request for a remembered login")
		}
		redirect, err := sendHydraAdminJSON(t.Context(), remembered.config, http.MethodPut, "/admin/oauth2/auth/requests/logout/accept", url.Values{"logout_challenge": {challenge}}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if to := remembered.follow(redirect.RedirectTo); to.String() != liveLogoutRedirect+"?state=bye" {
			t.Errorf("after the logout: %s", to)
		}
		if _, request := remembered.start(remembered.authorizeURL("")); request.Skip {
			t.Error("Hydra still remembers the login after the logout")
		}
	})
	t.Run("AnotherUserRestartsWithoutPrompt", func(t *testing.T) {
		live := newHydraLoginLive(t, true)
		live.signIn()
		live.subject = "kratos-2"
		challenge, request := live.start(live.authorizeURL(""))
		if !request.Skip || request.Subject != "kratos-1" || request.SessionID == "" {
			t.Fatalf("login request = %+v, want the remembered user", request)
		}
		challenge, request = live.start(live.accept(challenge))
		if request.Skip || request.Subject != "" || parseLoginDemand(request.RequestURL).fresh() {
			t.Fatalf("restarted login request = %+v", request)
		}
		if live.follow(live.accept(challenge)).Query().Get("consent_challenge") == "" {
			t.Fatal("the second user did not reach the consent")
		}
	})
	t.Run("PromptAndMaxAgeReachTheLoginRequest", func(t *testing.T) {
		live := newHydraLoginLive(t, true)
		live.signIn()
		if _, request := live.start(live.authorizeURL("&prompt=login")); request.Skip || !parseLoginDemand(request.RequestURL).login {
			t.Errorf("prompt=login: %+v", request)
		}
		// Hydra measures max_age from its own accept, not from the sign-in.
		if _, request := live.start(live.authorizeURL("&max_age=3600")); !request.Skip || parseLoginDemand(request.RequestURL).maxAge == nil {
			t.Errorf("max_age: %+v", request)
		}
	})
	// Login transactions refuse every spelling of a challenge but Hydra's own.
	t.Run("AChallengeHasOtherSpellings", func(t *testing.T) {
		live := newHydraLoginLive(t, true)
		challenge, request := live.start(live.authorizeURL(""))
		if !isHydraChallenge(challenge) {
			t.Fatalf("login transactions would refuse the challenge %q", challenge)
		}
		respelled := challenge[:9] + "\n" + challenge[9:]
		if same, err := getHydraLoginRequest(t.Context(), live.config, respelled); err != nil || same.SessionID != request.SessionID || isHydraChallenge(respelled) {
			t.Errorf("with a line break inside: %+v, %v; isHydraChallenge may not be needed any more", same, err)
		}
	})
	// The documented limit of the freshness check: Hydra obeys a prompt in the
	// form of a POST but records the query only, so nothing here can tell.
	t.Run("PromptInAPostedFormIsNotRecorded", func(t *testing.T) {
		live := newHydraLoginLive(t, true)
		live.signIn()
		resp, err := live.browser.PostForm(live.authorizeURL(""), url.Values{"prompt": {"login"}})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		location, err := resp.Location()
		if err != nil {
			t.Fatal(err)
		}
		request, err := getHydraLoginRequest(t.Context(), live.config, location.Query().Get("login_challenge"))
		if err != nil {
			t.Fatal(err)
		}
		if request.Skip {
			t.Fatalf("Hydra ignored the posted prompt: %+v", request)
		}
		if parseLoginDemand(request.RequestURL).fresh() {
			t.Error("Hydra records a posted prompt now; the limit in docs/oidc-provider.zh-CN.md can go")
		}
	})
}

// consentTo signs in, consents, and returns the last step of the authorization,
// which the browser carries back to Hydra.
func (live *hydraLoginLive) consentTo() (lastStep, consentRequestID string) {
	live.t.Helper()
	challenge, _ := live.start(live.authorizeURL(""))
	consentChallenge := live.follow(live.accept(challenge)).Query().Get("consent_challenge")
	request, err := getHydraConsentRequest(live.t.Context(), live.config, consentChallenge)
	if err != nil {
		live.t.Fatal(err)
	}
	redirect, err := sendHydraAdminJSON(live.t.Context(), live.config, http.MethodPut, "/admin/oauth2/auth/requests/consent/accept",
		url.Values{"consent_challenge": {consentChallenge}}, buildHydraConsentAcceptBody(hydraConsentAcceptBodyInput{
			GrantScope: []string{"openid"}, UserID: "u-1", ConsentRequestID: request.ConsentRequestID, GrantedAt: time.Now(),
		}))
	if err != nil {
		live.t.Fatal(err)
	}
	if request.ConsentRequestID == "" {
		live.t.Fatal("Hydra does not name the consent request")
	}
	return redirect.RedirectTo, request.ConsentRequestID
}

// exchange sends a code through the token endpoint of the backend.
func (live *hydraLoginLive) exchange(code string) (status int, answer map[string]any) {
	live.t.Helper()
	status, body := postTestForm(live.t, live.app, "/token", url.Values{
		"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {liveLoginRedirect},
		"client_id": {live.clientID}, "client_secret": {"live-secret-not-for-production"},
	})
	if err := json.Unmarshal([]byte(body), &answer); err != nil {
		live.t.Fatal(err)
	}
	return status, answer
}

// The last step of an authorization travels through the browser, which can
// repeat it. Hydra refuses that only while it remembers the first use, and a
// withdrawal deletes this memory.
func TestHydraWithdrawnConsentLive(t *testing.T) {
	for name, withdraw := range map[string]func(live *hydraLoginLive, consentRequestID string) error{
		"one application": func(live *hydraLoginLive, _ string) error {
			return RevokeHydraConsentSessions(t.Context(), live.config, live.subject, live.clientID)
		},
		"all applications": func(live *hydraLoginLive, _ string) error {
			return RevokeHydraConsentSessions(t.Context(), live.config, live.subject, "")
		},
		"one authorization": func(live *hydraLoginLive, consentRequestID string) error {
			return RevokeHydraConsentSessionByID(t.Context(), live.config, consentRequestID)
		},
		"everybody's, by an admin": func(live *hydraLoginLive, _ string) error {
			_, _, err := RevokeHydraClientConsentSessions(t.Context(), live.config, live.clientID, []string{live.subject})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			live := newHydraLoginLive(t, true)
			live.app.Post("/token", handleHydraTokenEndpoint(nil, live.config, DeviceFlowConfig{}, nil))
			lastStep, consentRequestID := live.consentTo()
			if status, answer := live.exchange(live.follow(lastStep).Query().Get("code")); status != http.StatusOK || answer["access_token"] == nil {
				t.Fatalf("before the withdrawal: status %d, %v", status, answer)
			}
			if again := live.follow(lastStep).Query(); again.Get("code") != "" {
				t.Fatal("Hydra took the same step twice without a withdrawal")
			}
			if err := withdraw(live, consentRequestID); err != nil {
				t.Fatal(err)
			}
			code := live.follow(lastStep).Query().Get("code")
			if code == "" {
				t.Fatal("Hydra remembers the use after the withdrawal now; the check in exchangeHydraCode may not be needed any more")
			}
			if status, answer := live.exchange(code); status != http.StatusBadRequest || answer["error"] != oauthErrorInvalidGrant || answer["access_token"] != nil {
				t.Errorf("after the withdrawal: status %d, error %v", status, answer["error"])
			}
			if sessions, err := ListHydraConsentSessions(t.Context(), live.config, live.subject); err != nil || len(sessions) != 0 {
				t.Errorf("%d authorizations are listed after the refusal, %v", len(sessions), err)
			}
			// The owner can consent again at once.
			lastStep, _ = live.consentTo()
			if status, answer := live.exchange(live.follow(lastStep).Query().Get("code")); status != http.StatusOK || answer["access_token"] == nil {
				t.Errorf("a new consent: status %d, error %v", status, answer["error"])
			}
		})
	}
}
