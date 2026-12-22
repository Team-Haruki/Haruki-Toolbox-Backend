package oauth2

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/idp"

	"github.com/gofiber/fiber/v3"
)

// newLinkedLogoutEnv has alice signed in here and elsewhere, and bob in a third
// browser. The logout request is for the login of the application here.
func newLinkedLogoutEnv(t *testing.T) *loginTransactionEnv {
	t.Helper()
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{Transactions: &LoginTransactions{FirstPartyClients: []string{fakeHydraClientID}}})
	env.hydra.clientAuthMethod = testClientWithSecret
	for session, identity := range map[string]string{"here": "alice", "elsewhere": "alice", "bobs": "bob"} {
		env.sessions[session] = &kratosTestSession{identity: identity, level: idp.FirstFactor, issued: time.Now(), signIn: time.Now()}
	}
	for sid, session := range map[string]string{fakeHydraLoginSessionID: "here", "sid-here-2": "here", "sid-here-3": "here", "sid-elsewhere": "elsewhere", "sid-bob": "bobs"} {
		if err := env.store.LinkHydraSession(t.Context(), sid, idp.Account{IdentityID: env.sessions[session].identity, SessionID: session}); err != nil {
			t.Fatal(err)
		}
	}
	env.session = "here"
	return env
}

func (env *loginTransactionEnv) openLogout() loginTransactionAnswer {
	return env.call(http.MethodGet, "/logout?logout_challenge=c", "")
}

// signOutAtKratos is what the logout page may do itself, before it accepts.
func (env *loginTransactionEnv) signOutAtKratos() {
	delete(env.sessions, env.session)
	env.session = ""
}

func (env *loginTransactionEnv) logout() loginTransactionAnswer {
	return env.call(http.MethodPost, "/logout/accept", `{"logoutChallenge":"c"}`)
}

// wantSignedOut expects sessions to be gone at Hydra and at Kratos, no others.
func (env *loginTransactionEnv) wantSignedOut(what string, sids, sessions []string) {
	env.t.Helper()
	ended := env.hydra.endedSessions()
	slices.Sort(ended)
	if !slices.Equal(ended, sids) {
		env.t.Errorf("%s: ended at Hydra %v, want %v", what, ended, sids)
	}
	for _, session := range []string{"here", "elsewhere", "bobs"} {
		if over := env.sessions[session] == nil; over != slices.Contains(sessions, session) {
			env.t.Errorf("%s: the Kratos session %q is over: %t", what, session, over)
		}
	}
}

func TestALogoutIsOnlyConfirmedForAnOwnClientAndTheSameSession(t *testing.T) {
	for name, test := range map[string]struct {
		change func(*loginTransactionEnv)
		skip   bool
	}{
		"our own client":            {func(*loginTransactionEnv) {}, true},
		"a third-party client":      {func(env *loginTransactionEnv) { env.pages.firstParty.ids = []string{"client-b"} }, false},
		"a client without a secret": {func(env *loginTransactionEnv) { env.hydra.clientAuthMethod = "none" }, false},
		"no client":                 {func(env *loginTransactionEnv) { env.hydra.logoutWithoutClient = true }, false},
		"another session":           {func(env *loginTransactionEnv) { env.session = "elsewhere" }, false},
		"another user":              {func(env *loginTransactionEnv) { env.session = "bobs" }, false},
		"nobody is signed in":       {func(env *loginTransactionEnv) { env.session = "" }, false},
		"no second factor yet":      {func(env *loginTransactionEnv) { env.sessions["here"].secondFactorSet = true }, false},
		"a login of unknown origin": {func(env *loginTransactionEnv) { env.db.HydraSession.Delete().ExecX(t.Context()) }, false},
		"no store":                  {func(env *loginTransactionEnv) { _ = env.db.Close() }, false},
		"no Kratos":                 {func(env *loginTransactionEnv) { env.kratosDown = "/" }, false},
		"no answer on the client":   {func(env *loginTransactionEnv) { env.hydra.clientStatus = http.StatusBadGateway }, false},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLinkedLogoutEnv(t)
			test.change(env)
			page := env.openLogout()
			if page.status != fiber.StatusOK || page.Data.Skip == nil || *page.Data.Skip != test.skip || page.Data.Challenge != "c" || page.cache != "no-store" {
				t.Errorf("logout request = %+v, want skip %t", page, test.skip)
			}
			env.wantSignedOut("before the accept", nil, nil)
		})
	}
	env := newLinkedLogoutEnv(t)
	env.hydra.failing = map[string]int{hydraLogoutRequestCall: http.StatusBadGateway}
	if page := env.openLogout(); page.status < 400 || page.Data.Skip != nil {
		t.Errorf("without Hydra: %+v", page)
	}
}

func TestALogoutEndsTheSessionOfTheBrowser(t *testing.T) {
	env := newLinkedLogoutEnv(t)
	if answer := env.logout(); answer.status != fiber.StatusOK || answer.Data.RedirectTo != "https://client.example.com/next" || answer.Data.Incomplete {
		t.Fatalf("logout = %+v", answer)
	}
	// Hydra ends the login of the request when the browser gets back to it.
	env.wantSignedOut("after the logout", []string{"sid-here-2", "sid-here-3"}, []string{"here"})
	for session, want := range map[string]int{"here": 1, "elsewhere": 1, "bobs": 1} {
		if sids, err := env.store.HydraSessions(t.Context(), session); err != nil || len(sids) != want {
			t.Errorf("logins still known of %q: %v, %v", session, sids, err)
		}
	}
	// Signing out twice, or signed out already, is no failure.
	if answer := env.logout(); answer.status != fiber.StatusOK || answer.Data.RedirectTo == "" || answer.Data.Incomplete {
		t.Fatalf("the second logout = %+v", answer)
	}
}

// The user has set up a second factor on another device. Kratos then says of the
// session here neither whose it is nor which one, but it is there all the same.
func TestALogoutWithoutTheSecondFactor(t *testing.T) {
	for name, test := range map[string]struct {
		change     func(*loginTransactionEnv)
		incomplete bool
		sids       []string
		sessions   []string
	}{
		"the session of the login": {func(*loginTransactionEnv) {}, false, []string{"sid-here-2", "sid-here-3"}, []string{"here"}},
		// What came from bob's session stays: which one that was, nobody says. Of
		// alice's, only what an ended session left behind goes.
		"somebody else's login": {
			func(env *loginTransactionEnv) { env.session, env.sessions["bobs"].secondFactorSet = "bobs", true }, true, nil, []string{"bobs"},
		},
		"somebody else's login that is over": {
			func(env *loginTransactionEnv) {
				env.session, env.sessions["bobs"].secondFactorSet = "bobs", true
				delete(env.sessions, "here")
			}, true, []string{"sid-here-2", "sid-here-3"}, []string{"here", "bobs"},
		},
		"a login of unknown origin": {
			func(env *loginTransactionEnv) {
				env.db.HydraSession.DeleteOneID(fakeHydraLoginSessionID).ExecX(t.Context())
			}, true, nil, []string{"here"},
		},
		"no store":              {func(env *loginTransactionEnv) { _ = env.db.Close() }, true, nil, []string{"here"}},
		"no answer to sessions": {func(env *loginTransactionEnv) { env.kratosDown = "/admin/sessions/" }, true, nil, []string{"here"}},
		"no answer to a logout": {func(env *loginTransactionEnv) { env.kratosDown = "/self-service/logout" }, true, nil, nil},
	} {
		for _, pageFirst := range []bool{false, true} {
			t.Run(name+map[bool]string{true: ", the page signs out first"}[pageFirst], func(t *testing.T) {
				env := newLinkedLogoutEnv(t)
				env.sessions["here"].secondFactorSet = true
				test.change(env)
				env.openLogout()
				if pageFirst {
					if test.sessions == nil {
						t.Skip("Kratos does not let the page sign out either")
					}
					env.signOutAtKratos()
				}
				// What was not found out the first time is not taken for done later.
				for _, attempt := range []string{"the first attempt", "the second attempt"} {
					if answer := env.logout(); answer.status != fiber.StatusOK || answer.Data.RedirectTo == "" || answer.Data.Incomplete != test.incomplete {
						t.Fatalf("%s = %+v, want incomplete %t", attempt, answer, test.incomplete)
					}
					env.wantSignedOut(attempt, test.sids, test.sessions)
				}
			})
		}
	}
}

// The page signs out at Kratos itself before it accepts, and nothing was noted
// when it was opened: the login of the request leads to the session. The answer
// of Kratos removes the cookie, but another tab may still send it.
func TestALogoutAfterThePageSignedOut(t *testing.T) {
	for _, cookie := range []string{"", "here"} {
		env := newLinkedLogoutEnv(t)
		delete(env.sessions, "here")
		env.session = cookie
		if answer := env.logout(); answer.status != fiber.StatusOK || answer.Data.Incomplete {
			t.Fatalf("cookie %q: logout = %+v", cookie, answer)
		}
		env.wantSignedOut("after the page signed out", []string{"sid-here-2", "sid-here-3"}, []string{"here"})
	}
}

// The page repeats an accept whose answer was lost or incomplete. By then the
// account session is over, and the login of the request leads to the others.
func TestARepeatedLogoutEndsWhatIsLeft(t *testing.T) {
	env := newLinkedLogoutEnv(t)
	env.hydra.stuckLogin = "sid-here-2"
	for _, attempt := range []string{"the first attempt", "the second attempt"} {
		if answer := env.logout(); answer.status != fiber.StatusOK || !answer.Data.Incomplete {
			t.Fatalf("%s = %+v, want it to be incomplete", attempt, answer)
		}
		// One login that fails does not hold up the others.
		env.wantSignedOut(attempt, []string{"sid-here-3"}, []string{"here"})
	}
	env.hydra.stuckLogin = ""
	if answer := env.logout(); answer.status != fiber.StatusOK || answer.Data.Incomplete {
		t.Fatalf("the last attempt = %+v", answer)
	}
	env.wantSignedOut("the last attempt", []string{"sid-here-2", "sid-here-3"}, []string{"here"})
}

// An application keeps its ID token for longer than the account session lives, and
// a new sign-in with a social account replaces a session that stays active. Either
// way the token is of an earlier session of the user than the browser has now.
func TestALogoutWithTheTokenOfAnEarlierSession(t *testing.T) {
	for _, expired := range []bool{true, false} {
		for _, pageFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("expired %t, the page signs out first %t", expired, pageFirst), func(t *testing.T) {
				env := newLinkedLogoutEnv(t)
				now := idp.Account{IdentityID: "alice", SessionID: "now"}
				env.sessions["now"] = &kratosTestSession{identity: "alice", level: idp.FirstFactor, issued: time.Now(), signIn: time.Now()}
				if err := env.store.LinkHydraSession(t.Context(), "sid-now", now); err != nil {
					t.Fatal(err)
				}
				if expired {
					delete(env.sessions, "here")
				}
				env.session = "now"
				if page := env.openLogout(); page.Data.Skip == nil || *page.Data.Skip {
					t.Errorf("logout request = %+v, want a question", page)
				}
				if pageFirst {
					env.signOutAtKratos()
					env.openLogout() // Reloaded: nobody is signed in any more.
				}
				if noted, err := env.store.LogoutSession(t.Context(), idp.Hash("c")); err != nil || noted != (idp.LogoutSession{Account: now}) {
					t.Fatalf("noted: %+v, %v", noted, err)
				}
				for _, attempt := range []string{"the first attempt", "the second attempt"} {
					if answer := env.logout(); answer.status != fiber.StatusOK || answer.Data.Incomplete {
						t.Fatalf("%s = %+v", attempt, answer)
					}
					env.wantSignedOut(attempt, []string{"sid-here-2", "sid-here-3", "sid-now"}, []string{"here"})
				}
				if env.sessions["now"] != nil {
					t.Error("the session of the browser is still active")
				}
			})
		}
	}
}

// The request comes without the cookie, but the session that the page was opened
// with is not over: whoever sends it does not end that one.
func TestALogoutFromElsewhereEndsNoSession(t *testing.T) {
	env := newLinkedLogoutEnv(t)
	env.openLogout()
	env.session = ""
	if answer := env.logout(); answer.status != fiber.StatusOK || !answer.Data.Incomplete {
		t.Fatalf("logout = %+v, want it to be incomplete", answer)
	}
	env.wantSignedOut("without the cookie", nil, nil)
}

// Nobody is signed in here, and the ID token is of a session that is not over.
// Whether it was one of this browser, nobody knows.
func TestALogoutWithoutASessionEndsNoOther(t *testing.T) {
	env := newLinkedLogoutEnv(t)
	env.session = ""
	if answer := env.logout(); answer.status != fiber.StatusOK || !answer.Data.Incomplete {
		t.Fatalf("logout = %+v", answer)
	}
	env.wantSignedOut("without a session", nil, nil)
}

// Somebody else's ID token leads bob to the logout page. When he confirms, he is
// signed out, and alice only from the login of that token.
func TestALogoutForAnotherSessionEndsOnlyTheBrowsersOwn(t *testing.T) {
	env := newLinkedLogoutEnv(t)
	env.session = "bobs"
	if answer := env.logout(); answer.status != fiber.StatusOK || answer.Data.Incomplete {
		t.Fatalf("logout = %+v", answer)
	}
	env.wantSignedOut("after bob's logout", []string{"sid-bob"}, []string{"bobs"})
}

func TestALogoutWithoutTheOtherServices(t *testing.T) {
	for name, test := range map[string]struct {
		change   func(*loginTransactionEnv)
		sids     []string
		sessions []string
	}{
		"no store":  {func(env *loginTransactionEnv) { _ = env.db.Close() }, nil, []string{"here"}},
		"no Kratos": {func(env *loginTransactionEnv) { env.kratosDown = "/" }, nil, nil},
		"Kratos keeps the session": {
			func(env *loginTransactionEnv) { env.kratosDown = "/admin/sessions/" }, []string{"sid-here-2", "sid-here-3"}, nil,
		},
		"Hydra ends no other login": {
			func(env *loginTransactionEnv) {
				env.hydra.failing = map[string]int{hydraLoginEndCall: http.StatusBadGateway}
			}, nil, []string{"here"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLinkedLogoutEnv(t)
			test.change(env)
			if answer := env.logout(); answer.status != fiber.StatusOK || answer.Data.RedirectTo != "https://client.example.com/next" || !answer.Data.Incomplete {
				t.Fatalf("logout = %+v, want it to go on and say that something is left", answer)
			}
			env.wantSignedOut(name, test.sids, test.sessions)
		})
	}

	// Without Hydra there is no logout, and then nothing must have changed.
	for _, call := range []string{hydraLogoutRequestCall, hydraLogoutAcceptCall} {
		env := newLinkedLogoutEnv(t)
		env.hydra.failing = map[string]int{call: http.StatusBadGateway}
		if answer := env.logout(); answer.status < 400 || answer.Data.RedirectTo != "" {
			t.Fatalf("%s fails: logout = %+v", call, answer)
		}
		env.wantSignedOut(call+" fails", nil, nil)
		env.hydra.failing = nil
		if answer := env.logout(); answer.status != fiber.StatusOK || answer.Data.Incomplete {
			t.Fatalf("the next attempt = %+v", answer)
		}
		env.wantSignedOut("the next attempt", []string{"sid-here-2", "sid-here-3"}, []string{"here"})
	}
}

func TestAnotherSitesPageCannotSignOut(t *testing.T) {
	env := newLinkedLogoutEnv(t)
	env.origin = "https://other.example.com"
	if answer := env.logout(); answer.status != fiber.StatusForbidden || env.hydra.called(hydraLogoutAcceptCall) {
		t.Fatalf("logout = %+v", answer)
	}
	env.wantSignedOut("another site's page", nil, nil)
}

func TestRevokedSessionsEndTheApplicationsLogins(t *testing.T) {
	env := newLinkedLogoutEnv(t)
	revoked := EndHydraSessionsOfIdentity(env.pages.hydra, env.store)
	env.hydra.stuckLogin = "sid-here-2"
	if err := revoked(t.Context(), "alice"); err == nil {
		t.Error("a login that did not end was not reported")
	}
	env.wantSignedOut("one is stuck", []string{fakeHydraLoginSessionID, "sid-elsewhere", "sid-here-3"}, nil)
	env.hydra.stuckLogin = ""
	for range 2 { // The first finds what is left, the second nothing.
		if err := revoked(t.Context(), "alice"); err != nil {
			t.Error(err)
		}
		env.wantSignedOut("alice was signed out", []string{fakeHydraLoginSessionID, "sid-elsewhere", "sid-here-2", "sid-here-3"}, nil)
	}
	_ = env.db.Close()
	if err := revoked(t.Context(), "bob"); err == nil {
		t.Error("the missing store was not reported")
	}
}

// The switch decides which logout the routes serve.
func TestLinkedLogoutIsOffByDefault(t *testing.T) {
	for _, linked := range []bool{false, true} {
		env := newLinkedLogoutEnv(t)
		app := fiber.New()
		helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{Router: app, SessionHandler: env.pages.sessions}
		registerHydraOAuth2Routes(helper, env.pages.hydra, DeviceFlowConfig{}, LoginPolicy{Transactions: &LoginTransactions{Store: env.store, LinkedLogout: linked}})
		for method, path := range map[string]string{http.MethodGet: LogoutPath, http.MethodPost: LogoutPath + "/accept"} {
			req := httptest.NewRequest(method, path+"?logout_challenge=c", nil)
			req.AddCookie(&http.Cookie{Name: "ory_kratos_session", Value: "here"})
			resp, err := app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != fiber.StatusOK || strings.Contains(string(body), `"skip"`) != (linked && method == http.MethodGet) {
				t.Errorf("linked %t: %s %s = %d %s", linked, method, path, resp.StatusCode, body)
			}
		}
		if over := env.sessions["here"] == nil; over != linked {
			t.Errorf("linked %t: the account session is over: %t", linked, over)
		}
	}
}
