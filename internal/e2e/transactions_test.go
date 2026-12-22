//go:build identity_e2e

package e2e

import (
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func needLoginTransactions(t *testing.T) {
	t.Helper()
	if !stack.loginTransactions {
		t.Skip("the stack runs without OAUTH2_LOGIN_TRANSACTIONS")
	}
}

// demand is an authorization request with further parameters, name after name and value.
func demand(parameters ...string) (options []oauth2.AuthCodeOption) {
	for pair := range slices.Chunk(parameters, 2) {
		options = append(options, oauth2.SetAuthURLParam(pair[0], pair[1]))
	}
	return options
}

// openLogin starts an authorization request and loads the login page.
func (b *browser) openLogin(authorization authorization, parameters ...string) (challenge string, request loginRequest) {
	b.t.Helper()
	challenge = b.openPage(authorization.url(demand(parameters...)...), "/oauth2/login", "login_challenge")
	return challenge, b.loginRequest(challenge)
}

// wantStep accepts a login that needs a step first and goes to the form for it.
func (b *browser) wantStep(what, challenge, step string) kratosForm {
	b.t.Helper()
	status, answer := b.acceptLogin(challenge)
	if status != http.StatusOK || answer.Code != "login_step_required" || answer.Step != step {
		b.t.Fatalf("%s: %d %+v, want the step %s", what, status, answer, step)
	}
	form := b.form("login/flows?id=" + b.openPage(answer.RedirectTo, "/user/login", "flow"))
	if form.ReturnTo != loginPage(challenge) {
		b.t.Fatalf("%s: the form leads to %q, want %q", what, form.ReturnTo, loginPage(challenge))
	}
	return form
}

func (b *browser) enterPassword(form kratosForm, user *account) {
	b.t.Helper()
	if status, _ := b.submit(form, map[string]any{"method": "password", "identifier": user.email, "password": user.password}); status != http.StatusOK {
		b.t.Fatalf("password: %d", status)
	}
}

// finish accepts a login that needs nothing more and checks whose tokens the application gets.
func (b *browser) finish(what string, authorization authorization, challenge string, user *account, acr string) {
	b.t.Helper()
	status, answer := b.acceptLogin(challenge)
	if status != http.StatusOK || answer.Code != "" {
		b.t.Fatalf("%s: %d %+v, want it accepted", what, status, answer)
	}
	token := authorization.redeem(b.consent(answer.RedirectTo))
	if subject, got := authorization.app.checkIDToken(token, authorization.nonce); subject != user.identityID || got != acr {
		b.t.Fatalf("%s: subject %q with acr %q, want %q with %q", what, subject, got, user.identityID, acr)
	}
}

// twin is a second browser with the cookies the first one has now.
func (b *browser) twin() *browser {
	b.t.Helper()
	twin := newBrowser(b.t)
	for _, origin := range []string{stack.api, stack.auth} {
		address, err := url.Parse(origin)
		if err != nil {
			b.t.Fatal(err)
		}
		twin.client.Jar.SetCookies(address, b.client.Jar.Cookies(address))
	}
	return twin
}

// TestPromptLoginNeedsASignInForTheRequest: a second factor that is set up, another sign-in and
// the old session are not what prompt=login asks for.
func TestPromptLoginNeedsASignInForTheRequest(t *testing.T) {
	needLoginTransactions(t)
	app := newApplication(t)
	b, user := newUser(t, "Prompted again")
	authorization := app.newAuthorization()
	challenge, _ := b.openLogin(authorization, "prompt", "login")
	b.wantStep("the old session", challenge, "reauthenticate")
	b.setUpTOTP(user)
	b.wantStep("a second factor that was set up", challenge, "reauthenticate")
	if status, _ := b.signIn(user, "?refresh=true"); status != http.StatusOK {
		t.Fatalf("sign-in: %d", status)
	}
	b.enterPassword(b.wantStep("a sign-in for something else", challenge, "reauthenticate"), user)
	b.finish("the sign-in for the request", authorization, challenge, user, "aal1")
}

// TestPromptLoginSignedOut: one sign-in is enough, with one factor or with two.
func TestPromptLoginSignedOut(t *testing.T) {
	needLoginTransactions(t)
	app := newApplication(t)
	b, user := newUser(t, "Signed-out user")
	for _, acr := range []string{"aal1", "aal2"} {
		if acr == "aal2" {
			b.setUpTOTP(user)
		}
		b.signOut()
		authorization := app.newAuthorization()
		challenge, _ := b.openLogin(authorization, "prompt", "login")
		returnTo := url.Values{"return_to": {loginPage(challenge)}}
		status, answer := b.signIn(user, "?"+returnTo.Encode())
		if acr == "aal2" {
			if status != http.StatusUnprocessableEntity {
				t.Fatalf("the password does not lead to the second factor: %d", status)
			}
			form := b.form("login/flows?id=" + b.openPage(answer.RedirectTo, "/user/login", "flow"))
			status, _ = b.submit(form, map[string]any{"method": "totp", "totp_code": totpCode(t, user.totpSecret)})
		}
		if status != http.StatusOK {
			t.Fatalf("sign-in: %d", status)
		}
		b.finish("the first sign-in, "+acr, authorization, challenge, user, acr)
	}
}

func TestMaxAge(t *testing.T) {
	needLoginTransactions(t)
	app := newApplication(t)
	b, user := newUser(t, "Aged user")
	authorization := app.newAuthorization()
	challenge, _ := b.openLogin(authorization, "max_age", "3600")
	b.finish("a sign-in that is recent enough", authorization, challenge, user, "aal1")

	time.Sleep(3 * time.Second)
	authorization = app.newAuthorization()
	challenge, _ = b.openLogin(authorization, "max_age", "1")
	b.enterPassword(b.wantStep("a sign-in that is too old", challenge, "reauthenticate"), user)
	b.finish("the new sign-in", authorization, challenge, user, "aal1")
}

func TestSecondFactorForAnApplication(t *testing.T) {
	needLoginTransactions(t)
	app := newApplication(t)
	b, user := newUser(t, "Second factor user")
	wantSetup := func(what string) {
		t.Helper()
		challenge, _ := b.openLogin(app.newAuthorization(), "acr_values", "aal2")
		if status, answer := b.acceptLogin(challenge); status != http.StatusForbidden || answer.Code != "second_factor_setup_required" {
			t.Fatalf("%s: %d %+v", what, status, answer)
		}
		status, answer := b.rejectLogin(challenge)
		if status != http.StatusOK {
			t.Fatalf("cancelling %s: %d %+v", what, status, answer)
		}
		if callback := b.open(answer.RedirectTo); callback.Query().Get("error") != "access_denied" {
			t.Errorf("cancelling %s leads to %s, want the application to hear of it", what, callback)
		}
	}
	wantSetup("without a second factor")
	b.setUpTOTP(user)
	b.removeTOTP()
	wantSetup("with a second factor that was removed again")

	b.setUpTOTP(user)
	authorization := app.newAuthorization()
	challenge, _ := b.openLogin(authorization, "acr_values", "aal2")
	form := b.wantStep("a second factor that was only set up", challenge, "second_factor")
	if status, _ := b.submit(form, map[string]any{"method": "totp", "totp_code": totpCode(t, user.totpSecret)}); status != http.StatusOK {
		t.Fatalf("second factor: %d", status)
	}
	b.finish("the second factor", authorization, challenge, user, "aal2")

	authorization = app.newAuthorization()
	challenge, _ = b.openLogin(authorization, "acr_values", "aal2")
	b.finish("a second factor used moments ago", authorization, challenge, user, "aal2")
}

// TestPromptNone: the application gets its answer without a page.
func TestPromptNone(t *testing.T) {
	needLoginTransactions(t)
	app := newApplication(t)
	b, _ := newUser(t, "Silent user")
	wantError := func(what, address, want string) {
		t.Helper()
		if callback := b.open(address); callback.Query().Get("error") != want {
			t.Errorf("%s: %s, want the error %s", what, callback, want)
		}
	}
	b.connect(app)
	if !stack.rememberLogin {
		wantError("Hydra answers without a page itself", app.newAuthorization().url(demand("prompt", "none")...), "login_required")
		return
	}
	// The consent was not remembered, and it is the next thing Hydra asks for.
	for want, parameters := range map[string][]string{
		"consent_required": {"prompt", "none"},
		"login_required":   {"prompt", "none", "acr_values", "aal2"},
	} {
		challenge, request := b.openLogin(app.newAuthorization(), parameters...)
		if request.RedirectTo != "" {
			t.Errorf("%v: the login page leads to %s", parameters, request.RedirectTo)
		}
		status, answer := b.acceptLogin(challenge)
		if status != http.StatusOK || answer.Code != "" {
			t.Fatalf("%v: %d %+v", parameters, status, answer)
		}
		wantError("signed in", answer.RedirectTo, want)
	}
	b.signOut()
	_, request := b.openLogin(app.newAuthorization(), "prompt", "none")
	wantError("nobody is signed in", request.RedirectTo, "login_required")
}

// TestAccountChange signs a second user in where the first one is signed in: the first one is
// signed out here and at Hydra, but not in other browsers.
func TestAccountChange(t *testing.T) {
	needLoginTransactions(t)
	app := newApplication(t)
	_, bob := newUser(t, "Second user")
	b, alice := newUser(t, "First user")
	elsewhere := newBrowser(t)
	if status, _ := elsewhere.signIn(alice, ""); status != http.StatusOK {
		t.Fatalf("sign-in elsewhere: %d", status)
	}
	b.connect(app)
	before := b.twin()
	if _, request := before.openLogin(app.newAuthorization()); request.Skip != stack.rememberLogin {
		t.Fatalf("Hydra remembers the first user: %t, want %t", request.Skip, stack.rememberLogin)
	}

	authorization := app.newAuthorization()
	challenge, _ := b.openLogin(authorization, "prompt", "login")
	form := b.wantStep("the first user", challenge, "reauthenticate")
	b.enterPassword(form, bob)
	if status, _ := before.whoAmI(nil); status != http.StatusOK {
		t.Fatalf("the first user is signed out before the second one has gone on: %d", status)
	}
	b.finish("the second user", authorization, challenge, bob, "aal1")

	if status, _ := before.whoAmI(nil); status != http.StatusUnauthorized {
		t.Errorf("the first user's session here: %d", status)
	}
	if _, request := before.openLogin(app.newAuthorization()); request.Skip {
		t.Error("Hydra still remembers the first user")
	}
	if status, userID := elsewhere.whoAmI(nil); status != http.StatusOK || userID != alice.userID {
		t.Errorf("the first user elsewhere: %d %q", status, userID)
	}
	if status, userID := b.whoAmI(nil); status != http.StatusOK || userID != bob.userID {
		t.Errorf("the second user: %d %q", status, userID)
	}
}

// TestAccountChangeAfterSignOut is the same without a demand of the application: the browser is
// signed in as somebody else than Hydra remembers.
func TestAccountChangeAfterSignOut(t *testing.T) {
	needLoginTransactions(t)
	app := newApplication(t)
	_, bob := newUser(t, "Later user")
	b, _ := newUser(t, "Earlier user")
	b.connect(app)
	b.signOut()
	if status, _ := b.signIn(bob, ""); status != http.StatusOK {
		t.Fatalf("sign-in: %d", status)
	}
	authorization := app.newAuthorization()
	challenge, request := b.openLogin(authorization)
	if request.Skip {
		status, answer := b.acceptLogin(challenge)
		if status != http.StatusOK || answer.RedirectTo != authorization.url() {
			t.Fatalf("accept: %d %+v, want the request to start again", status, answer)
		}
		challenge = b.openPage(answer.RedirectTo, "/oauth2/login", "login_challenge")
		if b.loginRequest(challenge).Skip {
			t.Fatal("Hydra still remembers the earlier user")
		}
	}
	b.finish("the later user", authorization, challenge, bob, "aal1")
}

// TestLoginPageOpenedTwice opens one login page twice, two of them at once, and one of them in
// another browser.
func TestLoginPageOpenedTwice(t *testing.T) {
	needLoginTransactions(t)
	app := newApplication(t)
	b, user := newUser(t, "Two pages user")
	first, second := app.newAuthorization(), app.newAuthorization()
	firstChallenge, _ := b.openLogin(first)
	b.loginRequest(firstChallenge)
	secondChallenge, _ := b.openLogin(second)
	b.finish("the page opened last", second, secondChallenge, user, "aal1")

	// The old page of an answered request starts the request again.
	if request := b.loginRequest(secondChallenge); request.RedirectTo != second.url() {
		t.Errorf("the answered page leads to %q, want the request again", request.RedirectTo)
	}
	status, answer := b.acceptLogin(secondChallenge)
	if status != http.StatusOK || answer.RedirectTo != second.url() {
		t.Fatalf("accepting it again: %d %+v, want the request again", status, answer)
	}
	if status, answer := b.rejectLogin(secondChallenge); status != http.StatusOK || answer.RedirectTo != second.url() {
		t.Errorf("cancelling it afterwards: %d %+v, want the request again", status, answer)
	}
	if status, answer := b.acceptLogin(secondChallenge[:9] + "\n" + secondChallenge[9:]); status != http.StatusBadRequest {
		t.Errorf("accepting it in another spelling: %d %+v", status, answer)
	}
	b.finish("the request started again", second, b.openPage(answer.RedirectTo, "/oauth2/login", "login_challenge"), user, "aal1")

	other, _ := newUser(t, "Other browser user")
	var refusal decision
	if status := other.call(http.MethodGet, "/api/oauth2/login?login_challenge="+url.QueryEscape(firstChallenge), nil, &refusal); status != http.StatusForbidden || refusal.Code != "login_other_browser" {
		t.Errorf("the page in another browser: %d %+v", status, refusal)
	}
	if status, answer := other.acceptLogin(firstChallenge); status != http.StatusForbidden || answer.Code != "login_other_browser" {
		t.Errorf("accepting it in another browser: %d %+v", status, answer)
	}
	if status, answer := other.rejectLogin(firstChallenge); status != http.StatusForbidden || answer.Code != "login_other_browser" {
		t.Errorf("cancelling it in another browser: %d %+v", status, answer)
	}
}

// TestMissingStore takes the identity state away: no new sign-in, no application login, but whoever
// is signed in stays so.
func TestMissingStore(t *testing.T) {
	needLoginTransactions(t)
	app := newApplication(t)
	b, user := newUser(t, "Patient user")
	store := func(state string) {
		t.Helper()
		if output, err := exec.Command("../../external/e2e/stack.sh", "idp", state).CombinedOutput(); err != nil {
			t.Fatalf("stack.sh idp %s: %v: %s", state, err, output)
		}
	}
	authorization := app.newAuthorization()
	challenge, _ := b.openLogin(authorization)
	store("off")
	t.Cleanup(func() { store("on") })

	var refusal decision
	if status := b.call(http.MethodGet, "/api/oauth2/login?login_challenge="+url.QueryEscape(challenge), nil, &refusal); status != http.StatusServiceUnavailable || refusal.Code != "login_state_unavailable" {
		t.Errorf("login request: %d %+v", status, refusal)
	}
	if status, answer := b.acceptLogin(challenge); status != http.StatusServiceUnavailable || answer.Code != "login_state_unavailable" {
		t.Errorf("accept: %d %+v", status, answer)
	}
	if status, _ := b.whoAmI(nil); status != http.StatusOK {
		t.Errorf("a session from before: %d", status)
	}
	elsewhere := newBrowser(t)
	if status, _ := elsewhere.signIn(user, ""); status < http.StatusInternalServerError {
		t.Errorf("a sign-in that cannot be recorded: %d", status)
	}
	if status, _ := elsewhere.whoAmI(nil); status != http.StatusUnauthorized {
		t.Errorf("after that sign-in: %d", status)
	}

	store("on")
	b.finish("the same page afterwards", authorization, challenge, user, "aal1")
	if status, _ := elsewhere.signIn(user, ""); status != http.StatusOK {
		t.Errorf("a sign-in afterwards: %d", status)
	}
}
