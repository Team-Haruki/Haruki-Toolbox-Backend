//go:build identity_e2e

package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"golang.org/x/oauth2"
)

const (
	appCallback = "https://app.e2e.test/callback"
	appGoodbye  = "https://app.e2e.test/goodbye"
)

// application is an OAuth2 client that knows nothing but the issuer.
type application struct {
	t *testing.T
	oauth2.Config
	issuer, jwks, endSession string
	http                     *http.Client
}

// newApplication registers a public client of somebody else.
func newApplication(t *testing.T) *application {
	t.Helper()
	return registerApplication(t, "", "none")
}

// registerApplication registers a client under an ID, or under one that Hydra picks.
func registerApplication(t *testing.T, id, authMethod string) *application {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"client_id": id, "client_name": "End to end app", "token_endpoint_auth_method": authMethod,
		"grant_types": []string{"authorization_code", "refresh_token"}, "response_types": []string{"code"},
		"scope": "openid offline_access user:read", "redirect_uris": []string{appCallback}, "post_logout_redirect_uris": []string{appGoodbye},
	})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := direct.Post(stack.hydraAdmin+"/admin/clients", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var client struct {
		ID     string `json:"client_id"`
		Secret string `json:"client_secret"`
	}
	if err := json.UnmarshalRead(resp.Body, &client); err != nil || client.ID == "" {
		t.Fatalf("registering the application: %d %v", resp.StatusCode, err)
	}

	app := &application{t: t, http: &http.Client{Transport: stack, Timeout: 30 * time.Second}}
	var discovery struct {
		Issuer        string `json:"issuer"`
		Authorization string `json:"authorization_endpoint"`
		Token         string `json:"token_endpoint"`
		JWKS          string `json:"jwks_uri"`
		EndSession    string `json:"end_session_endpoint"`
	}
	app.get(stack.api+"/.well-known/openid-configuration", "", &discovery)
	app.issuer, app.jwks, app.endSession = discovery.Issuer, discovery.JWKS, discovery.EndSession
	app.Config = oauth2.Config{
		ClientID: client.ID, ClientSecret: client.Secret, RedirectURL: appCallback, Scopes: []string{"openid", "offline_access", "user:read"},
		Endpoint: oauth2.Endpoint{AuthURL: discovery.Authorization, TokenURL: discovery.Token, AuthStyle: oauth2.AuthStyleInParams},
	}
	return app
}

// get reads a JSON document, as the bearer of a token when one is given.
func (app *application) get(address, bearer string, answer any) (status int) {
	app.t.Helper()
	req, err := http.NewRequestWithContext(app.t.Context(), http.MethodGet, address, nil)
	if err != nil {
		app.t.Fatal(err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := app.http.Do(req)
	if err != nil {
		app.t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.UnmarshalRead(resp.Body, answer); err != nil {
		app.t.Fatalf("GET %s: %d %v", address, resp.StatusCode, err)
	}
	return resp.StatusCode
}

// profile asks for the user's profile, the resource the token is for.
func (app *application) profile(bearer string) (status int, userID string) {
	app.t.Helper()
	var answer struct {
		UpdatedData struct {
			UserID string `json:"userId"`
		} `json:"updatedData"`
	}
	status = app.get(stack.api+"/api/oauth2/user/profile", bearer, &answer)
	return status, answer.UpdatedData.UserID
}

func (app *application) context() context.Context {
	return context.WithValue(app.t.Context(), oauth2.HTTPClient, app.http)
}

func (app *application) refresh(token *oauth2.Token) (*oauth2.Token, error) {
	return app.TokenSource(app.context(), &oauth2.Token{RefreshToken: token.RefreshToken}).Token()
}

// idTokenClaims are the claims of an ID token that the tests look at.
type idTokenClaims struct {
	jwt.RegisteredClaims
	Nonce string `json:"nonce"`
	ACR   string `json:"acr"`
	// SignIn is for our own applications alone.
	SignIn *signInClaim `json:"seiunx_auth"`
}

// checkIDToken verifies the ID token of an answer with the published keys and returns its subject
// and how strongly the user signed in, if the token tells.
func (app *application) checkIDToken(token *oauth2.Token, nonce string) (subject, acr string) {
	app.t.Helper()
	claims := app.idTokenClaims(token, nonce)
	return claims.Subject, claims.ACR
}

func (app *application) idTokenClaims(token *oauth2.Token, nonce string) (claims idTokenClaims) {
	app.t.Helper()
	raw, _ := token.Extra("id_token").(string)
	_, err := jwt.ParseWithClaims(raw, &claims, app.signingKey, jwt.WithValidMethods([]string{"RS256"}),
		jwt.WithIssuer(app.issuer), jwt.WithAudience(app.ClientID), jwt.WithExpirationRequired())
	if err != nil {
		app.t.Fatalf("ID token: %v", err)
	}
	if claims.Nonce != nonce {
		app.t.Errorf("ID token: nonce %q, want %q", claims.Nonce, nonce)
	}
	return claims
}

func (app *application) signingKey(token *jwt.Token) (any, error) {
	var set struct {
		Keys []struct {
			ID string `json:"kid"`
			N  string `json:"n"`
			E  string `json:"e"`
		} `json:"keys"`
	}
	app.get(app.jwks, "", &set)
	for _, key := range set.Keys {
		if key.ID == token.Header["kid"] {
			n, err := base64.RawURLEncoding.DecodeString(key.N)
			e, err2 := base64.RawURLEncoding.DecodeString(key.E)
			return &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}, errors.Join(err, err2)
		}
	}
	return nil, fmt.Errorf("the issuer does not publish key %v", token.Header["kid"])
}

// authorization is one run of the authorization code flow with PKCE.
type authorization struct {
	app                    *application
	state, nonce, verifier string
}

func (app *application) newAuthorization() authorization {
	return authorization{app: app, state: rand.Text(), nonce: rand.Text(), verifier: oauth2.GenerateVerifier()}
}

func (a authorization) url(options ...oauth2.AuthCodeOption) string {
	return a.app.AuthCodeURL(a.state, append(options, oauth2.S256ChallengeOption(a.verifier), oauth2.SetAuthURLParam("nonce", a.nonce))...)
}

// redeem checks the callback the browser ended at and exchanges the code.
func (a authorization) redeem(callback *url.URL) *oauth2.Token {
	a.app.t.Helper()
	query := callback.Query()
	if callback.Scheme+"://"+callback.Host+callback.Path != appCallback || query.Get("code") == "" || query.Get("state") != a.state {
		a.app.t.Fatalf("callback: %s", callback)
	}
	token, err := a.app.Exchange(a.app.context(), query.Get("code"), oauth2.VerifierOption(a.verifier))
	if err != nil {
		a.app.t.Fatal(err)
	}
	return token
}

// openPage navigates to an address that has to lead to a page of the frontend and returns the
// value the page finds in its query.
func (b *browser) openPage(address, page, parameter string) string {
	b.t.Helper()
	at := b.open(address)
	if value := at.Query().Get(parameter); value != "" && at.Scheme+"://"+at.Host+at.Path == stack.frontend+page {
		return value
	}
	b.t.Fatalf("reached %s, want %s with a %s", at, page, parameter)
	return ""
}

// decision is what the frontend gets for an accept: where to go on, or why not.
type decision struct {
	RedirectTo string `json:"redirect_to"`
	Code       string `json:"code"`
	// Step is what the user has to do at RedirectTo first, with login transactions.
	Step string `json:"step"`
	// Incomplete says that a logout left something signed in, with linked logout.
	Incomplete bool `json:"incomplete"`
}

func (b *browser) acceptLogin(challenge string) (status int, answer decision) {
	b.t.Helper()
	status = b.call(http.MethodPost, "/api/oauth2/login/accept", map[string]any{"loginChallenge": challenge}, &answer)
	return status, answer
}

func (b *browser) rejectLogin(challenge string) (status int, answer decision) {
	b.t.Helper()
	status = b.call(http.MethodPost, "/api/oauth2/login/reject", map[string]any{"loginChallenge": challenge}, &answer)
	return status, answer
}

// consentRequest is what the consent page learns about the request it was opened for.
type consentRequest struct {
	// Skip has the page grant everything without asking.
	Skip  bool     `json:"skip"`
	Scope []string `json:"requested_scope"`
}

func (b *browser) consentRequest(challenge string) (request consentRequest) {
	b.t.Helper()
	if status := b.call(http.MethodGet, "/api/oauth2/consent?consent_challenge="+url.QueryEscape(challenge), nil, &request); status != http.StatusOK || len(request.Scope) == 0 {
		b.t.Fatalf("consent request: %d %+v", status, request)
	}
	return request
}

// consent grants everything asked for on the consent page and returns the callback.
func (b *browser) consent(address string) (callback *url.URL) {
	b.t.Helper()
	challenge := b.openPage(address, "/oauth2/consent", "consent_challenge")
	request := b.consentRequest(challenge)
	var answer decision
	if status := b.call(http.MethodPost, "/api/oauth2/consent/accept", map[string]any{"consentChallenge": challenge, "grantScope": request.Scope}, &answer); status != http.StatusOK {
		b.t.Fatalf("consent: %d %+v", status, answer)
	}
	return b.open(answer.RedirectTo)
}

// authorize runs an authorization request in a browser that is signed in, up to the callback.
func (b *browser) authorize(address string) (callback *url.URL) {
	b.t.Helper()
	status, answer := b.acceptLogin(b.openPage(address, "/oauth2/login", "login_challenge"))
	if status != http.StatusOK {
		b.t.Fatalf("login: %d %+v", status, answer)
	}
	return b.consent(answer.RedirectTo)
}

func (b *browser) connect(app *application) *oauth2.Token {
	b.t.Helper()
	authorization := app.newAuthorization()
	return authorization.redeem(b.authorize(authorization.url()))
}

// loginRequest is what the login page learns about the request it was opened for.
type loginRequest struct {
	// Skip says that Hydra remembers a login of this browser.
	Skip   bool `json:"skip"`
	Client struct {
		Name string `json:"client_name"`
	} `json:"client"`
	// RedirectTo is set when there is nothing to show, with login transactions.
	RedirectTo string `json:"redirect_to"`
}

// loginPage is the address of the login page for a challenge.
func loginPage(challenge string) string {
	return stack.frontend + "/oauth2/login?" + url.Values{"login_challenge": {challenge}}.Encode()
}

func (b *browser) loginRequest(challenge string) (request loginRequest) {
	b.t.Helper()
	if status := b.call(http.MethodGet, "/api/oauth2/login?login_challenge="+url.QueryEscape(challenge), nil, &request); status != http.StatusOK {
		b.t.Fatalf("login request: %d", status)
	}
	return request
}

func TestAuthorizationCode(t *testing.T) {
	app := newApplication(t)
	b, user := newUser(t, "OAuth2 user")
	b.signOut()

	authorization := app.newAuthorization()
	challenge := b.openPage(authorization.url(), "/oauth2/login", "login_challenge")
	if request := b.loginRequest(challenge); request.Client.Name != "End to end app" {
		t.Errorf("login request: %+v", request)
	}
	if status, _ := b.acceptLogin(challenge); status != http.StatusUnauthorized {
		t.Fatalf("accepting the login without a session: %d", status)
	}
	if status, _ := b.signIn(user, ""); status != http.StatusOK {
		t.Fatalf("sign-in: %d", status)
	}
	status, login := b.acceptLogin(challenge)
	if status != http.StatusOK {
		t.Fatalf("accepting the login: %d %+v", status, login)
	}
	token := authorization.redeem(b.consent(login.RedirectTo))
	if subject, _ := app.checkIDToken(token, authorization.nonce); subject != user.identityID {
		t.Errorf("subject %q, want the Kratos identity %q", subject, user.identityID)
	}

	idToken, _ := token.Extra("id_token").(string)
	for name, bearer := range map[string]string{"no token": "", "an ID token": idToken, "a refresh token": token.RefreshToken} {
		if status, _ := app.profile(bearer); status != http.StatusUnauthorized {
			t.Errorf("profile with %s: %d", name, status)
		}
	}
	if status, userID := app.profile(token.AccessToken); status != http.StatusOK || userID != user.userID {
		t.Fatalf("profile: %d, user %q, want %q", status, userID, user.userID)
	}

	refreshed, err := app.refresh(token)
	if err != nil {
		t.Fatal(err)
	}
	if refreshed.AccessToken == token.AccessToken || refreshed.RefreshToken == token.RefreshToken {
		t.Error("the refresh returned a token that was used before")
	}
	if status, userID := app.profile(refreshed.AccessToken); status != http.StatusOK || userID != user.userID {
		t.Errorf("profile after the refresh: %d, user %q, want %q", status, userID, user.userID)
	}

	// Hydra looks for the code challenge only when it is about to issue the code.
	if callback := b.authorize(app.AuthCodeURL("state-without-pkce")); callback.Query().Get("error") != "invalid_request" {
		t.Errorf("a request without a code challenge: %s", callback)
	}
}

func TestRevokedGrant(t *testing.T) {
	app, other := newApplication(t), newApplication(t)
	b, user := newUser(t, "Revoking user")
	token, otherToken := b.connect(app), b.connect(other)
	if status := b.call(http.MethodDelete, "/api/user/"+user.userID+"/oauth2/authorizations/"+app.ClientID, nil, nil); status != http.StatusOK {
		t.Fatalf("revoking the grant: %d", status)
	}
	if status, _ := app.profile(token.AccessToken); status != http.StatusUnauthorized {
		t.Errorf("access token of the revoked grant: %d", status)
	}
	var refused *oauth2.RetrieveError
	if _, err := app.refresh(token); !errors.As(err, &refused) || refused.ErrorCode != "invalid_grant" {
		t.Errorf("refresh token of the revoked grant: %v", err)
	}
	if status, _ := other.profile(otherToken.AccessToken); status != http.StatusOK {
		t.Errorf("access token of the other application: %d", status)
	}
}

// logoutURL is where the application sends a user who wants to sign out.
func (app *application) logoutURL(token *oauth2.Token) string {
	app.t.Helper()
	idToken, _ := token.Extra("id_token").(string)
	return app.endSession + "?" + url.Values{
		"id_token_hint": {idToken}, "post_logout_redirect_uri": {appGoodbye}, "state": {"bye"},
	}.Encode()
}

// remembered tells whether Hydra remembers a login of this browser.
func (b *browser) remembered(app *application) bool {
	b.t.Helper()
	return b.loginRequest(b.openPage(app.newAuthorization().url(), "/oauth2/login", "login_challenge")).Skip
}

// TestLogoutByApplication covers RP-initiated logout. The user is asked on the frontend's
// logout page only when OAUTH2_REMEMBER_LOGIN_SESSION is on, and Hydra has to forget the login
// then; otherwise it sends the browser straight back.
func TestLogoutByApplication(t *testing.T) {
	app := newApplication(t)
	b, _ := newUser(t, "Leaving user")
	logout := app.logoutURL(b.connect(app))
	if b.remembered(app) != stack.rememberLogin {
		t.Errorf("Hydra remembers the login: %t, want %t", !stack.rememberLogin, stack.rememberLogin)
	}

	if stack.rememberLogin {
		challenge := b.openPage(logout, "/logout", "logout_challenge")
		var request struct {
			Client struct {
				ID string `json:"client_id"`
			} `json:"client"`
		}
		if status := b.call(http.MethodGet, "/api/oauth2/logout?logout_challenge="+url.QueryEscape(challenge), nil, &request); status != http.StatusOK || request.Client.ID != app.ClientID {
			t.Errorf("logout request: %d %+v", status, request)
		}
		// The page ends the Kratos session as well.
		b.signOut()
		var answer decision
		if status := b.call(http.MethodPost, "/api/oauth2/logout/accept", map[string]any{"logoutChallenge": challenge}, &answer); status != http.StatusOK {
			t.Fatalf("accepting the logout: %d %+v", status, answer)
		}
		logout = answer.RedirectTo
	}
	if at := b.open(logout); at.String() != appGoodbye+"?state=bye" {
		t.Errorf("after the logout: %s", at)
	}
	if b.remembered(app) {
		t.Error("Hydra still remembers the login after the logout")
	}
	want := http.StatusOK
	if stack.rememberLogin {
		want = http.StatusUnauthorized
	}
	if status, _ := b.whoAmI(nil); status != want {
		t.Errorf("the session here after the logout: %d, want %d", status, want)
	}
}

// TestPromptLogin asks for prompt=login in a browser that is signed in already. The first
// block is the whole expectation: whether that old session is good enough.
func TestPromptLogin(t *testing.T) {
	wantStatus, wantCode := http.StatusOK, ""
	if stack.loginTransactions {
		wantCode = "login_step_required"
	} else if stack.enforceFreshLogin {
		wantStatus, wantCode = http.StatusForbidden, "fresh_login_required"
	}

	app := newApplication(t)
	b, user := newUser(t, "Prompted user")
	time.Sleep(time.Second) // the backend compares whole seconds
	authorization := app.newAuthorization()
	challenge := b.openPage(authorization.url(oauth2.SetAuthURLParam("prompt", "login")), "/oauth2/login", "login_challenge")
	status, answer := b.acceptLogin(challenge)
	if status != wantStatus || answer.Code != wantCode {
		t.Fatalf("accepting the login with the old session: %d %q, want %d %q", status, answer.Code, wantStatus, wantCode)
	}
	if wantCode != "" {
		if status, _ := b.signIn(user, "?"+url.Values{"refresh": {"true"}, "return_to": {loginPage(challenge)}}.Encode()); status != http.StatusOK {
			t.Fatalf("signing in again: %d", status)
		}
		if status, answer = b.acceptLogin(challenge); status != http.StatusOK || answer.Code != "" {
			t.Fatalf("accepting the login with the new session: %d %+v", status, answer)
		}
	}
	token := authorization.redeem(b.consent(answer.RedirectTo))
	if status, userID := app.profile(token.AccessToken); status != http.StatusOK || userID != user.userID {
		t.Errorf("profile: %d, user %q, want %q", status, userID, user.userID)
	}
}
