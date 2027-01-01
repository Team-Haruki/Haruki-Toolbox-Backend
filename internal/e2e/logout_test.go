//go:build identity_e2e

package e2e

import (
	"net/http"
	"net/url"
	"testing"
)

func needLinkedLogout(t *testing.T) {
	t.Helper()
	if !stack.linkedLogout {
		t.Skip("the stack runs without OAUTH2_LINKED_LOGOUT")
	}
}

// logoutRequest is what the logout page learns about the request it was opened for.
type logoutRequest struct {
	// Skip has the page accept without asking the user.
	Skip bool   `json:"skip"`
	Code string `json:"code"`
}

func (b *browser) logoutRequest(challenge string) (status int, request logoutRequest) {
	b.t.Helper()
	status = b.call(http.MethodGet, "/api/oauth2/logout?logout_challenge="+url.QueryEscape(challenge), nil, &request)
	return status, request
}

func (b *browser) acceptLogout(challenge string) (status int, answer decision) {
	b.t.Helper()
	status = b.call(http.MethodPost, "/api/oauth2/logout/accept", map[string]any{"logoutChallenge": challenge}, &answer)
	return status, answer
}

// signInTwice gives a browser two logins at Hydra from one session. It returns the browser as it
// was after the first, and the token of the second.
func signInTwice(t *testing.T, app *application, name string) (b *browser, user *account, before *browser, logout string) {
	t.Helper()
	b, user = newUser(t, name)
	b.connect(app)
	before = b.twin()
	authorization := app.newAuthorization()
	challenge, _ := b.openLogin(authorization, "prompt", "login")
	b.enterPassword(b.wantStep("prompt=login", challenge, "reauthenticate"), user)
	_, answer := b.acceptLogin(challenge)
	return b, user, before, app.logoutURL(authorization.redeem(b.consent(answer.RedirectTo)))
}

// TestLinkedLogout: the session here ends with every login that came from it, those of the
// user's other browser stay. Only our own application may skip the question.
func TestLinkedLogout(t *testing.T) {
	needLinkedLogout(t)
	for name, test := range map[string]struct {
		app  *application
		skip bool
	}{"our own application": {newFirstPartyApplication(t), true}, "a third party's": {newApplication(t), false}} {
		t.Run(name, func(t *testing.T) {
			app := *test.app
			app.t = t
			b, user, before, logout := signInTwice(t, &app, "Linked user")
			elsewhere := newBrowser(t)
			if status, _ := elsewhere.signIn(user, ""); status != http.StatusOK {
				t.Fatalf("sign-in elsewhere: %d", status)
			}
			elsewhere.connect(&app)
			for where, browser := range map[string]*browser{"the first login": before, "the second login": b, "the other browser": elsewhere} {
				if !browser.remembered(&app) {
					t.Fatalf("%s is not remembered", where)
				}
			}

			challenge := b.openPage(logout, "/logout", "logout_challenge")
			if status, request := b.logoutRequest(challenge); status != http.StatusOK || request.Skip != test.skip {
				t.Errorf("logout request: %d %+v, want skip %t", status, request, test.skip)
			}
			if status, _ := b.whoAmI(nil); status != http.StatusOK {
				t.Fatalf("signed out before the accept: %d", status)
			}
			status, answer := b.acceptLogout(challenge)
			if status != http.StatusOK || answer.Incomplete {
				t.Fatalf("logout: %d %+v", status, answer)
			}
			if status, _ := b.whoAmI(nil); status != http.StatusUnauthorized {
				t.Errorf("the session here: %d", status)
			}
			if at := b.open(answer.RedirectTo); at.String() != appGoodbye+"?state=bye" {
				t.Errorf("after the logout: %s", at)
			}
			for where, browser := range map[string]*browser{"the first login": before, "the second login": b} {
				if browser.remembered(&app) {
					t.Errorf("Hydra still remembers %s", where)
				}
			}
			if status, _ := elsewhere.whoAmI(nil); status != http.StatusOK || !elsewhere.remembered(&app) {
				t.Errorf("the other browser was signed out: %d", status)
			}
		})
	}
}

// TestLogoutOfAnUnnamedSession: Kratos does not tell the backend which session the browser has.
// Either it has ended already, or the user has set up a second factor in another browser since. The
// logins that came from it end all the same.
func TestLogoutOfAnUnnamedSession(t *testing.T) {
	needLinkedLogout(t)
	for name, test := range map[string]struct {
		change func(b, elsewhere *browser, user *account)
		kratos int // what Kratos then says of the session here
	}{
		"signed out already":    {func(b, _ *browser, _ *account) { b.signOut() }, http.StatusUnauthorized},
		"second factor missing": {func(_, elsewhere *browser, user *account) { elsewhere.setUpTOTP(user) }, http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			app := newFirstPartyApplication(t)
			b, user, before, logout := signInTwice(t, app, "Unnamed session")
			elsewhere := newBrowser(t)
			if status, _ := elsewhere.signIn(user, ""); status != http.StatusOK {
				t.Fatalf("sign-in elsewhere: %d", status)
			}
			elsewhere.connect(app)
			challenge := b.openPage(logout, "/logout", "logout_challenge")
			test.change(b, elsewhere, user)
			whoami := func() int {
				return b.fetch(http.MethodGet, stack.auth+"/sessions/whoami", nil, nil, &struct{}{})
			}
			if status := whoami(); status != test.kratos {
				t.Fatalf("the session here before the logout: %d, want %d", status, test.kratos)
			}
			if status, request := b.logoutRequest(challenge); status != http.StatusOK || request.Skip {
				t.Errorf("logout request: %d %+v, want a question", status, request)
			}
			status, answer := b.acceptLogout(challenge)
			if status != http.StatusOK || answer.Incomplete {
				t.Fatalf("logout: %d %+v", status, answer)
			}
			if status := whoami(); status != http.StatusUnauthorized {
				t.Errorf("the session here after the logout: %d", status)
			}
			if at := b.open(answer.RedirectTo); at.String() != appGoodbye+"?state=bye" {
				t.Errorf("after the logout: %s", at)
			}
			if b.remembered(app) || before.remembered(app) {
				t.Error("Hydra still remembers a login of the session here")
			}
			if !elsewhere.remembered(app) {
				t.Error("the other browser was signed out")
			}
		})
	}
}

// TestLogoutOfAnEarlierSession: the application's ID token is of an earlier session of the user than
// the browser has now, and that one has ended or not. Both go, whether or not the page signs out at
// Kratos before it accepts.
func TestLogoutOfAnEarlierSession(t *testing.T) {
	needLinkedLogout(t)
	for name, test := range map[string]struct{ ended, pageFirst bool }{
		"ended, the page signs out first": {true, true},
		"active, the page only accepts":   {false, false},
	} {
		t.Run(name, func(t *testing.T) {
			app := newFirstPartyApplication(t)
			earlier, user, before, logout := signInTwice(t, app, "Earlier session")
			if test.ended {
				earlier.signOut()
			}
			b := newBrowser(t)
			if status, _ := b.signIn(user, ""); status != http.StatusOK {
				t.Fatalf("sign-in: %d", status)
			}
			b.connect(app)
			challenge := b.openPage(logout, "/logout", "logout_challenge")
			if status, request := b.logoutRequest(challenge); status != http.StatusOK || request.Skip {
				t.Errorf("logout request: %d %+v, want a question", status, request)
			}
			if test.pageFirst {
				b.signOut()
			}
			status, answer := b.acceptLogout(challenge)
			if status != http.StatusOK || answer.Incomplete {
				t.Fatalf("logout: %d %+v", status, answer)
			}
			if at := b.open(answer.RedirectTo); at.String() != appGoodbye+"?state=bye" {
				t.Errorf("after the logout: %s", at)
			}
			for where, browser := range map[string]*browser{"the browser": b, "the earlier session": earlier, "its first login": before} {
				if status, _ := browser.whoAmI(nil); status != http.StatusUnauthorized || browser.remembered(app) {
					t.Errorf("%s: %d, or Hydra still remembers the login", where, status)
				}
			}
		})
	}
}

// TestLogoutOfSomebodyElse opens a logout with the ID token of another user.
func TestLogoutOfSomebodyElse(t *testing.T) {
	needLinkedLogout(t)
	app := newFirstPartyApplication(t)
	alice, _ := newUser(t, "Token owner")
	b, _ := newUser(t, "Visitor")
	b.connect(app)
	challenge := b.openPage(app.logoutURL(alice.connect(app)), "/logout", "logout_challenge")
	if status, request := b.logoutRequest(challenge); status != http.StatusOK || request.Skip {
		t.Errorf("logout request: %d %+v, want a question", status, request)
	}
	if status, answer := b.acceptLogout(challenge); status != http.StatusOK || answer.Incomplete {
		t.Fatalf("logout: %d %+v", status, answer)
	}
	if status, _ := b.whoAmI(nil); status != http.StatusUnauthorized || b.remembered(app) {
		t.Errorf("the visitor, who agreed, is still signed in: %d", status)
	}
	if status, _ := alice.whoAmI(nil); status != http.StatusOK {
		t.Errorf("the owner of the token was signed out of the account: %d", status)
	}
}

// TestRevokedSessions: an administrator signs a user out everywhere, at Hydra too, and learns when
// that did not work. Deleting a user does the same.
func TestRevokedSessions(t *testing.T) {
	needLinkedLogout(t)
	app := newApplication(t)
	b, user := newUser(t, "Revoked user")
	elsewhere := newBrowser(t)
	if status, _ := elsewhere.signIn(user, ""); status != http.StatusOK {
		t.Fatalf("sign-in elsewhere: %d", status)
	}
	deleted, deletedUser := newUser(t, "Deleted user")
	admin, administrator := newUser(t, "Administrator")
	admin.setUpTOTP(administrator)
	runStack(t, "admin", administrator.userID)
	for _, browser := range []*browser{b, elsewhere, deleted, admin} {
		browser.connect(app)
	}
	forceLogout := func(wantCleared bool) {
		t.Helper()
		var answer struct {
			Cleared bool `json:"clearedSessions"`
		}
		wantStatus := http.StatusServiceUnavailable
		if wantCleared {
			wantStatus = http.StatusOK
		}
		if status := admin.call(http.MethodPost, "/api/admin/users/"+user.userID+"/force-logout", nil, &answer); status != wantStatus || answer.Cleared != wantCleared {
			t.Fatalf("force-logout: %d %+v, want cleared %t", status, answer, wantCleared)
		}
	}
	switchOff(t, "hydra")
	forceLogout(false)
	switchOn(t, "hydra")
	if status, _ := b.whoAmI(nil); status != http.StatusUnauthorized || !b.remembered(app) {
		t.Fatalf("without Hydra only the session at Kratos ends: %d", status)
	}
	forceLogout(true)
	for where, browser := range map[string]*browser{"here": b, "elsewhere": elsewhere} {
		if status, _ := browser.whoAmI(nil); status != http.StatusUnauthorized || browser.remembered(app) {
			t.Errorf("%s: %d, or Hydra still remembers the login", where, status)
		}
	}

	if status := admin.call(http.MethodPost, "/api/admin/me/reauth", map[string]any{"password": administrator.password}, nil); status != http.StatusOK {
		t.Fatalf("the administrator's password: %d", status)
	}
	if status := admin.call(http.MethodDelete, "/api/admin/users/"+deletedUser.userID+"/permanent", map[string]any{"confirmUserId": deletedUser.userID}, nil); status != http.StatusOK {
		t.Fatalf("deletion: %d", status)
	}
	if status, _ := deleted.whoAmI(nil); status != http.StatusUnauthorized || deleted.remembered(app) {
		t.Errorf("the deleted user: %d, or Hydra still remembers the login", status)
	}
	if status, _ := admin.whoAmI(nil); status != http.StatusOK || !admin.remembered(app) {
		t.Errorf("another user was signed out: %d", status)
	}
}

// TestLogoutWithoutTheStore: the user is asked, signed out, and told that it is incomplete.
func TestLogoutWithoutTheStore(t *testing.T) {
	needLinkedLogout(t)
	app := newFirstPartyApplication(t)
	b, _, before, logout := signInTwice(t, app, "Leaving without the store")
	challenge := b.openPage(logout, "/logout", "logout_challenge")
	switchOff(t, "idp")
	if status, request := b.logoutRequest(challenge); status != http.StatusOK || request.Skip {
		t.Errorf("logout request: %d %+v, want a question", status, request)
	}
	status, answer := b.acceptLogout(challenge)
	if status != http.StatusOK || !answer.Incomplete {
		t.Fatalf("logout: %d %+v, want it to go on and to be incomplete", status, answer)
	}
	if status, _ := b.whoAmI(nil); status != http.StatusUnauthorized {
		t.Errorf("the session here: %d", status)
	}
	if at := b.open(answer.RedirectTo); at.String() != appGoodbye+"?state=bye" {
		t.Errorf("after the logout: %s", at)
	}
	switchOn(t, "idp")
	if b.remembered(app) || !before.remembered(app) {
		t.Error("Hydra forgets the login of the request, and only that one")
	}
}

// TestLogoutWithoutHydra: nothing changes until Hydra is there again.
func TestLogoutWithoutHydra(t *testing.T) {
	needLinkedLogout(t)
	app := newFirstPartyApplication(t)
	b, _, before, logout := signInTwice(t, app, "Leaving without Hydra")
	challenge := b.openPage(logout, "/logout", "logout_challenge")
	switchOff(t, "hydra")
	if status, _ := b.logoutRequest(challenge); status < http.StatusInternalServerError {
		t.Errorf("logout request: %d", status)
	}
	if status, answer := b.acceptLogout(challenge); status < http.StatusInternalServerError || answer.RedirectTo != "" {
		t.Errorf("logout: %d %+v", status, answer)
	}
	if status, _ := b.whoAmI(nil); status != http.StatusOK {
		t.Errorf("the session here: %d", status)
	}
	switchOn(t, "hydra")
	status, answer := b.acceptLogout(challenge)
	if status != http.StatusOK || answer.Incomplete {
		t.Fatalf("the same page afterwards: %d %+v", status, answer)
	}
	if at := b.open(answer.RedirectTo); at.String() != appGoodbye+"?state=bye" {
		t.Errorf("after the logout: %s", at)
	}
	if status, _ := b.whoAmI(nil); status != http.StatusUnauthorized || b.remembered(app) || before.remembered(app) {
		t.Errorf("after the logout: %d, or Hydra still remembers a login", status)
	}
}
