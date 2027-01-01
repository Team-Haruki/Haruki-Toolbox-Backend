package oauth2

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/idp"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/idppg"

	json "encoding/json/v2"
	"entgo.io/ent/dialect"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

const (
	testKratosBrowserURL = "https://auth.example.com"
	testLoginFrontendURL = "https://toolbox.example.com"
	testLoginHookToken   = "a-token-only-kratos-knows"
	testLoginChallenge   = "bGMtc2VjcmV0MQ=="
)

// kratosTestSession is a session of the fake Kratos. Its cookie value is its ID.
type kratosTestSession struct {
	identity        string
	level           string
	issued, signIn  time.Time
	secondFactorSet bool // set up, but not used for this session: Kratos lets nobody in
}

// loginTransactionEnv runs the login page's endpoints and the login hook with a
// fake Hydra, a fake Kratos and a real store.
type loginTransactionEnv struct {
	t     *testing.T
	app   *fiber.App
	hydra *fakeHydraAdmin
	db    *idppg.Client
	sql   *entsql.Driver
	store *idp.Store
	pages *loginTransactions
	// The browser: its session and its transaction cookie.
	session string
	cookie  string
	origin  string // of its page; empty: ours

	mu            sync.Mutex
	sessions      map[string]*kratosTestSession
	secondFactors map[string]bool // identities that have set one up
	// When credentials last changed, by type. The others were never changed.
	credentials map[string]time.Time
	kratosDown  string        // the paths below this one fail
	now         time.Duration // offset of the handlers' clock
}

func newLoginTransactionEnv(t *testing.T, requestURL string, policy LoginPolicy) *loginTransactionEnv {
	t.Helper()
	driver, err := entsql.Open(dialect.SQLite, "file:"+filepath.Join(t.TempDir(), "idp.db")+"?_fk=1&_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	env := &loginTransactionEnv{
		t: t, hydra: &fakeHydraAdmin{requestURL: requestURL}, db: idppg.NewClient(idppg.Driver(driver)), sql: driver,
		sessions: map[string]*kratosTestSession{}, secondFactors: map[string]bool{}, credentials: map[string]time.Time{},
	}
	t.Cleanup(func() { _ = env.db.Close() })
	env.store = idp.NewStore(env.db, true)
	if err := env.store.Migrate(t.Context()); err != nil {
		t.Fatal(err)
	}
	kratos := httptest.NewServer(http.HandlerFunc(env.serveKratos))
	t.Cleanup(kratos.Close)
	sessions := harukiAPIHelper.NewSessionHandler(nil, "")
	sessions.ConfigureIdentityProvider("kratos", kratos.URL, kratos.URL, "", "", true, true, time.Second, nil)

	sessions.ConfigureTrustedBrowserOrigins(testLoginFrontendURL)

	var options LoginTransactions
	if policy.Transactions != nil {
		options = *policy.Transactions
	}
	options.Store, options.KratosBrowserURL, options.FrontendURL = env.store, testKratosBrowserURL+"/", testLoginFrontendURL+"/"
	policy.Transactions = &options
	transactions := newLoginTransactions(env.hydra.start(t), sessions, policy)
	transactions.now = func() time.Time { return time.Now().Add(env.now) }
	env.pages = transactions
	env.app = fiber.New(fiber.Config{JSONEncoder: jsoncodec.Marshal, JSONDecoder: jsoncodec.Unmarshal})
	RegisterLoginHookRoute(env.app, LoginHookOptions{Store: env.store, Token: testLoginHookToken, FrontendURL: testLoginFrontendURL + "/"})
	env.app.Get("/login", transactions.handleGet)
	env.app.Get("/logout", transactions.handleGetLogout)
	env.app.Post("/logout/accept", transactions.handleAcceptLogout)
	env.app.Use(func(c fiber.Ctx) error {
		env.mu.Lock()
		session := env.sessions[env.session]
		env.mu.Unlock()
		if session == nil {
			return c.SendStatus(fiber.StatusUnauthorized)
		}
		c.Locals("userID", "u-"+session.identity)
		c.Locals("identityID", session.identity)
		c.Locals("kratosSessionID", env.session)
		return c.Next()
	})
	env.app.Post("/accept", transactions.handleAccept)
	env.app.Post("/reject", handleHydraRejectLogin(transactions.hydra, transactions))
	return env
}

func (env *loginTransactionEnv) serveKratos(w http.ResponseWriter, r *http.Request) {
	env.mu.Lock()
	defer env.mu.Unlock()
	if env.kratosDown != "" && strings.HasPrefix(r.URL.Path, env.kratosDown) {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	if identity, found := strings.CutPrefix(r.URL.Path, "/admin/identities/"); found {
		// Kratos makes an entry for security keys with every identity.
		credentials := map[string]any{"password": map[string]any{"type": "password", "config": map[string]any{}}, "webauthn": map[string]any{"type": "webauthn", "config": map[string]any{}}}
		if env.secondFactors[identity] {
			credentials["totp"] = map[string]any{"type": "totp"}
		}
		for method, changed := range env.credentials {
			credentials[method] = map[string]any{"type": method, "updated_at": changed}
		}
		_ = json.MarshalWrite(w, map[string]any{"id": identity, "credentials": credentials})
		return
	}
	id, admin := strings.CutPrefix(r.URL.Path, "/admin/sessions/")
	if !admin {
		if len(r.Cookies()) != 1 {
			env.t.Errorf("Kratos got the cookies %v", r.Cookies())
		}
		id = r.Cookies()[0].Value
	}
	session := env.sessions[id]
	switch {
	case session == nil && admin:
		w.WriteHeader(http.StatusNotFound)
	case session == nil:
		w.WriteHeader(http.StatusUnauthorized)
	case r.URL.Path == "/self-service/logout/browser":
		_ = json.MarshalWrite(w, map[string]any{"logout_token": "logout-" + id})
	case r.URL.Path == "/self-service/logout":
		if r.URL.Query().Get("token") != "logout-"+id {
			env.t.Errorf("logout with the token of another session: %s", r.URL)
		}
		delete(env.sessions, id)
		w.WriteHeader(http.StatusNoContent)
	case !admin && session.secondFactorSet:
		w.WriteHeader(http.StatusForbidden)
	case r.Method == http.MethodDelete:
		delete(env.sessions, id)
		w.WriteHeader(http.StatusNoContent)
	default:
		_ = json.MarshalWrite(w, map[string]any{
			"id": id, "active": true, "authenticator_assurance_level": session.level,
			"issued_at":        session.issued.UTC().Format(time.RFC3339Nano),
			"authenticated_at": session.signIn.UTC().Format(time.RFC3339Nano),
			"expires_at":       session.issued.Add(24 * time.Hour).UTC().Format(time.RFC3339Nano),
			"identity":         map[string]any{"id": session.identity},
		})
	}
}

// signIn is a sign-in with a password in this browser that returns to an
// address. It begins a session or, with the ID of an existing one, refreshes it.
func (env *loginTransactionEnv) signIn(session, identity, returnTo string) {
	env.t.Helper()
	env.signInWith("password", session, identity, returnTo)
}

func (env *loginTransactionEnv) signInWith(method, session, identity, returnTo string) {
	env.t.Helper()
	now := time.Now().UTC()
	reported := kratosNoSession
	env.mu.Lock()
	if existing := env.sessions[session]; existing != nil {
		existing.signIn, reported = now, session
	} else {
		env.sessions[session] = &kratosTestSession{identity: identity, level: idp.FirstFactor, issued: now, signIn: now}
	}
	env.session = session
	env.mu.Unlock()
	env.report(kratosLogin{Type: "browser", ReturnTo: returnTo, Method: method, AssuranceLevel: idp.FirstFactor, SessionID: reported, AuthenticatedAt: now, IdentityID: identity})
}

// useSecondFactor is the second step of a sign-in in the session of the browser.
func (env *loginTransactionEnv) useSecondFactor(returnTo string) {
	env.t.Helper()
	now := time.Now().UTC()
	env.mu.Lock()
	session := env.sessions[env.session]
	session.level, session.signIn = idp.SecondFactor, now
	env.mu.Unlock()
	env.report(kratosLogin{Type: "browser", ReturnTo: returnTo, Method: "totp", AssuranceLevel: idp.SecondFactor, SessionID: env.session, AuthenticatedAt: now, IdentityID: session.identity})
}

// setUpSecondFactor adds a second factor without a sign-in: no login hook.
func (env *loginTransactionEnv) setUpSecondFactor() {
	env.mu.Lock()
	defer env.mu.Unlock()
	session := env.sessions[env.session]
	session.level, env.secondFactors[session.identity] = idp.SecondFactor, true
}

func (env *loginTransactionEnv) report(login kratosLogin) {
	env.t.Helper()
	if status := env.hook(testLoginHookToken, login); status != fiber.StatusNoContent {
		env.t.Fatalf("login hook: %d", status)
	}
}

func (env *loginTransactionEnv) hook(token string, body any) int {
	env.t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		env.t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, LoginHookPath, strings.NewReader(string(encoded)))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := env.app.Test(req)
	if err != nil {
		env.t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

// loginTransactionAnswer reads the envelope by its wire names.
type loginTransactionAnswer struct {
	status int
	cookie *http.Cookie
	cache  string
	Data   struct {
		Code               string     `json:"code"`
		Step               string     `json:"step"`
		Challenge          string     `json:"challenge"`
		RedirectTo         string     `json:"redirect_to"`
		FreshLoginRequired bool       `json:"fresh_login_required"`
		FreshLoginAfter    *time.Time `json:"fresh_login_after"`
		Skip               *bool      `json:"skip"`
		Incomplete         bool       `json:"incomplete"`
	} `json:"updatedData"`
}

func (env *loginTransactionEnv) call(method, path, body string) loginTransactionAnswer {
	env.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", cmp.Or(env.origin, testLoginFrontendURL))
	for name, value := range map[string]string{loginTransactionCookie: env.cookie, "ory_kratos_session": env.session, "unrelated": "cookie"} {
		if value != "" {
			req.AddCookie(&http.Cookie{Name: name, Value: value})
		}
	}
	resp, err := env.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
	if err != nil {
		env.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	answer := loginTransactionAnswer{status: resp.StatusCode, cache: resp.Header.Get("Cache-Control")}
	for _, cookie := range resp.Cookies() {
		if cookie.Name == loginTransactionCookie {
			answer.cookie, env.cookie = cookie, cookie.Value
		}
	}
	if resp.StatusCode != fiber.StatusUnauthorized {
		if err := json.Unmarshal(raw, &answer); err != nil {
			env.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
	return answer
}

func (env *loginTransactionEnv) load() loginTransactionAnswer {
	return env.call(http.MethodGet, "/login?login_challenge="+testLoginChallenge, "")
}

func (env *loginTransactionEnv) accept() loginTransactionAnswer {
	// The browser claims whatever it likes; none of it counts.
	return env.call(http.MethodPost, "/accept", `{"loginChallenge":"`+testLoginChallenge+`","acr":"aal2","amr":["totp"]}`)
}

func (env *loginTransactionEnv) reject() loginTransactionAnswer {
	return env.call(http.MethodPost, "/reject", `{"loginChallenge":"`+testLoginChallenge+`"}`)
}

func loginPageOf(challenge string) string {
	return testLoginFrontendURL + "/oauth2/login?login_challenge=" + url.QueryEscape(challenge)
}

func (env *loginTransactionEnv) wantAccepted(what, subject, acr string) {
	env.t.Helper()
	answer := env.accept()
	body := env.hydra.body(hydraLoginAcceptCall)
	if answer.status != fiber.StatusOK || answer.Data.RedirectTo != "https://client.example.com/next" || answer.Data.Code != "" {
		env.t.Fatalf("%s: accept = %+v, want it accepted", what, answer)
	}
	if body["subject"] != subject || body["acr"] != acr {
		env.t.Fatalf("%s: Hydra got %v, want subject %s and acr %s", what, body, subject, acr)
	}
}

// wantStep expects the way to Kratos and back to the page, and no answer to Hydra.
func (env *loginTransactionEnv) wantStep(what, step string) {
	env.t.Helper()
	answer := env.accept()
	if answer.status != fiber.StatusOK || answer.Data.Code != "login_step_required" || answer.Data.Step != step {
		env.t.Fatalf("%s: accept = %+v, want the step %s", what, answer, step)
	}
	target, err := url.Parse(answer.Data.RedirectTo)
	if err != nil {
		env.t.Fatal(err)
	}
	query, wantLevel := target.Query(), map[string]string{"second_factor": "aal2"}[step]
	if target.Scheme+"://"+target.Host+target.Path != testKratosBrowserURL+"/self-service/login/browser" ||
		query.Get("refresh") != "true" || query.Get("aal") != wantLevel || query.Get("return_to") != loginPageOf(testLoginChallenge) {
		env.t.Fatalf("%s: redirect_to = %s", what, target)
	}
	if env.hydra.called(hydraLoginAcceptCall) || env.hydra.called(hydraLoginRejectCall) {
		env.t.Fatalf("%s: Hydra got an answer", what)
	}
}

func (env *loginTransactionEnv) wantRefused(what string, answer loginTransactionAnswer, status int, code string) {
	env.t.Helper()
	if answer.status != status || answer.Data.Code != code || answer.Data.RedirectTo != "" {
		env.t.Fatalf("%s: %+v, want %d %s", what, answer, status, code)
	}
	if env.hydra.called(hydraLoginAcceptCall) {
		env.t.Fatalf("%s: Hydra got an accept", what)
	}
}

func TestAnOrdinaryLoginWithTransactions(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
	page := env.load()
	if page.status != fiber.StatusOK || page.Data.Challenge != testLoginChallenge || page.Data.RedirectTo != "" || page.Data.FreshLoginRequired || page.cache != "no-store" {
		t.Fatalf("login request = %+v", page)
	}
	if c := page.cookie; c == nil || !c.Secure || !c.HttpOnly || c.Path != "/" || c.Domain != "" || c.SameSite != http.SameSiteLaxMode || c.MaxAge != 2*3600 || !c.Expires.IsZero() || len(c.Value) < 26 {
		t.Fatalf("cookie = %+v", c)
	}
	if answer := env.accept(); answer.status != fiber.StatusUnauthorized {
		t.Fatalf("accept without a session = %+v", answer)
	}
	env.signIn("session-1", "alice", "")
	env.wantAccepted("signed in", "alice", "aal1")
	if again := env.load(); again.cookie == nil || again.cookie.Value != page.cookie.Value || again.cookie.MaxAge != page.cookie.MaxAge || again.Data.RedirectTo != fakeHydraBrowserURL {
		t.Fatalf("the page of an answered request = %+v", again)
	}
	if account, err := env.store.HydraSession(t.Context(), fakeHydraLoginSessionID); err != nil || account != (idp.Account{IdentityID: "alice", SessionID: "session-1"}) {
		t.Fatalf("the Hydra session came from %+v, %v", account, err)
	}
}

func TestPromptLoginNeedsASignInForTheRequest(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL+"&prompt=login", LoginPolicy{})
	env.signIn("session-1", "alice", "")
	if page := env.load(); !page.Data.FreshLoginRequired || page.Data.FreshLoginAfter == nil || page.Data.FreshLoginAfter.After(time.Now()) {
		t.Fatalf("login request = %+v", page)
	}
	env.wantStep("signed in before", "reauthenticate")
	env.signIn("session-1", "alice", loginPageOf("YW5vdGhlcg=="))
	env.wantStep("signed in for another request", "reauthenticate")
	env.signIn("session-1", "alice", testLoginFrontendURL+"/user?login_challenge="+testLoginChallenge)
	env.wantStep("signed in on the way to another page", "reauthenticate")
	env.setUpSecondFactor()
	env.wantStep("set up a second factor", "reauthenticate")
	env.useSecondFactor(loginPageOf(testLoginChallenge))
	env.wantStep("used the second factor alone", "reauthenticate")
	env.signIn("session-1", "alice", loginPageOf(testLoginChallenge)+"&_login_success=1")
	env.wantAccepted("signed in for the request", "alice", "aal2")
}

// A signed-out user signs in once, not twice.
func TestPromptLoginAcceptsTheSignInThatBeginsTheSession(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL+"&prompt=login", LoginPolicy{})
	env.load()
	env.signIn("session-1", "alice", loginPageOf(testLoginChallenge))
	env.wantAccepted("the first sign-in", "alice", "aal1")
}

func TestMaxAgeComparesTheSignInTime(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL+"&max_age=300", LoginPolicy{})
	env.signIn("session-1", "alice", "")
	env.now = 10 * time.Minute
	if page := env.load(); !page.Data.FreshLoginRequired || page.Data.FreshLoginAfter == nil {
		t.Fatalf("login request = %+v", page)
	}
	env.wantStep("signed in 10 minutes ago", "reauthenticate")
	env.now = 4 * time.Minute
	env.wantAccepted("signed in 4 minutes ago", "alice", "aal1")
}

func TestSecondFactorCountsWhenItWasUsedLately(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL+"&acr_values=aal2", LoginPolicy{})
	env.signIn("session-1", "alice", "")
	env.setUpSecondFactor()
	env.load()
	env.wantStep("only set up", "second_factor")
	env.useSecondFactor("")
	env.now = secondFactorMaxAge + time.Minute
	env.wantStep("used too long ago", "second_factor")
	env.now = secondFactorMaxAge - time.Minute
	env.wantAccepted("used lately, for whatever it was", "alice", "aal2")
}

func TestWithoutASecondFactorTheRequestFails(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL+"&acr_values=aal1+aal2", LoginPolicy{})
	env.signIn("session-1", "alice", "")
	env.load()
	env.wantRefused("no second factor", env.accept(), fiber.StatusForbidden, "second_factor_setup_required")
	env.setUpSecondFactor()
	env.useSecondFactor("")
	for call, answer := range map[string]loginTransactionAnswer{"login request": env.load(), "accept": env.accept()} {
		if answer.status != fiber.StatusOK || answer.Data.RedirectTo != env.hydra.requestURL || env.hydra.called(hydraLoginAcceptCall) {
			t.Fatalf("%s after setting one up: %+v, want the request to start again", call, answer)
		}
	}

	// Cancelling must reach the application, or the user is sent in a circle.
	env.hydra.failing = map[string]int{hydraLoginRejectCall: http.StatusServiceUnavailable}
	if answer := env.reject(); answer.status != fiber.StatusServiceUnavailable {
		t.Fatalf("reject = %+v", answer)
	}
	env.hydra.failing = nil
	if answer := env.reject(); answer.status != fiber.StatusOK || answer.Data.RedirectTo != "https://client.example.com/next" || env.hydra.body(hydraLoginRejectCall)["error"] != "access_denied" {
		t.Fatalf("reject = %+v, want it to reach Hydra", answer)
	}
	for call, answer := range map[string]loginTransactionAnswer{"accept": env.accept(), "reject": env.reject()} {
		if answer.status != fiber.StatusOK || answer.Data.RedirectTo != env.hydra.requestURL || env.hydra.called(hydraLoginAcceptCall) {
			t.Fatalf("%s after cancelling: %+v, want the request to start again", call, answer)
		}
	}
}

// A session keeps its level when the user removes the second factor.
func TestARemovedSecondFactorIsNotAskedFor(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL+"&acr_values=aal2", LoginPolicy{})
	env.signIn("session-1", "alice", "")
	env.setUpSecondFactor()
	env.kratosDown = "/admin/identities/"
	env.wantRefused("Kratos does not tell", env.accept(), fiber.StatusServiceUnavailable, "login_state_unavailable")
	env.kratosDown = ""
	env.wantStep("only set up", "second_factor")
	delete(env.secondFactors, "alice")
	env.wantRefused("removed again", env.accept(), fiber.StatusForbidden, "second_factor_setup_required")
}

func TestPromptNoneAnswersTheClient(t *testing.T) {
	for name, test := range map[string]struct {
		query    string
		signedIn bool
		answer   func(*loginTransactionEnv) loginTransactionAnswer
	}{
		"nobody is signed in":         {"prompt=none", false, (*loginTransactionEnv).load},
		"the sign-in is too old":      {"prompt=none&max_age=60", true, func(env *loginTransactionEnv) loginTransactionAnswer { env.load(); return env.accept() }},
		"the second factor is absent": {"prompt=none&acr_values=aal2", true, func(env *loginTransactionEnv) loginTransactionAnswer { env.load(); return env.accept() }},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLoginTransactionEnv(t, fakeHydraBrowserURL+"&"+test.query, LoginPolicy{})
			if test.signedIn {
				env.signIn("session-1", "alice", "")
				env.now = time.Hour
			}
			if answer := test.answer(env); answer.status != fiber.StatusOK || answer.Data.RedirectTo != "https://client.example.com/next" {
				t.Fatalf("answer = %+v", answer)
			}
			if env.hydra.called(hydraLoginAcceptCall) || env.hydra.body(hydraLoginRejectCall)["error"] != "login_required" {
				t.Fatalf("Hydra: accept %v, reject %v", env.hydra.called(hydraLoginAcceptCall), env.hydra.body(hydraLoginRejectCall))
			}
			// A page that does not follow the address signs the user in and tries again.
			env.signIn("session-1", "alice", loginPageOf(testLoginChallenge))
			if answer := env.accept(); answer.Data.RedirectTo != env.hydra.requestURL {
				t.Fatalf("accept afterwards = %+v", answer)
			}
		})
	}
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL+"&prompt=none", LoginPolicy{})
	env.signIn("session-1", "alice", "")
	if page := env.load(); page.Data.RedirectTo != "" {
		t.Fatalf("login request = %+v", page)
	}
	env.wantAccepted("a session that is good enough", "alice", "aal1")
}

func TestAnotherAccountEndsTheFirstOne(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL+"&prompt=login", LoginPolicy{})
	env.signIn("session-1", "alice", "")
	alice := idp.Account{IdentityID: "alice", SessionID: "session-1"}
	elsewhere := idp.Account{IdentityID: "alice", SessionID: "session-elsewhere"}
	for sid, account := range map[string]idp.Account{"sid-1": alice, "sid-2": alice, "sid-3": elsewhere} {
		if err := env.store.LinkHydraSession(t.Context(), sid, account); err != nil {
			t.Fatal(err)
		}
	}
	env.load()
	env.session = "session-2"
	env.signIn("session-2", "bob", "")
	env.wantStep("the other account did not sign in for the request", "reauthenticate")
	if len(env.hydra.endedSessions()) != 0 || env.sessions["session-1"] == nil {
		t.Fatal("the first account was signed out before the second one had signed in")
	}
	env.signIn("session-2", "bob", loginPageOf(testLoginChallenge))

	env.hydra.failing = map[string]int{hydraLoginEndCall: http.StatusInternalServerError}
	env.wantRefused("Hydra does not end the sessions", env.accept(), fiber.StatusServiceUnavailable, "login_state_unavailable")
	env.hydra.failing = nil
	env.wantAccepted("the other account", "bob", "aal1")
	ended := env.hydra.endedSessions()
	slices.Sort(ended)
	if !slices.Equal(ended, []string{"sid-1", "sid-2"}) || env.sessions["session-1"] != nil {
		t.Fatalf("ended at Hydra: %v, session at Kratos: %+v", ended, env.sessions["session-1"])
	}
	if sids, err := env.store.HydraSessions(t.Context(), "session-1"); err != nil || len(sids) != 0 {
		t.Fatalf("still known: %v %v", sids, err)
	}
}

// Kratos does not refresh the session of a user who signs in again with a social
// account, it begins another one. The first must not stay behind, neither at
// Kratos nor as the origin of the applications' logins.
func TestAReplacedSessionIsEnded(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL+"&prompt=login", LoginPolicy{})
	env.signIn("session-1", "alice", "")
	if err := env.store.LinkHydraSession(t.Context(), "sid-1", idp.Account{IdentityID: "alice", SessionID: "session-1"}); err != nil {
		t.Fatal(err)
	}
	env.load()
	env.wantStep("the old session", "reauthenticate")
	env.signIn("session-2", "alice", loginPageOf(testLoginChallenge))
	env.wantAccepted("the new session", "alice", "aal1")
	if env.sessions["session-1"] != nil || env.sessions["session-2"] == nil || len(env.hydra.endedSessions()) != 0 {
		t.Fatalf("sessions at Kratos %v, ended at Hydra %v", env.sessions, env.hydra.endedSessions())
	}

	// The next request finds the new session, and somebody else signs in.
	env.db.LoginTransaction.Delete().ExecX(t.Context())
	env.load()
	env.signIn("session-3", "bob", loginPageOf(testLoginChallenge))
	env.wantAccepted("the other account", "bob", "aal1")
	ended := env.hydra.endedSessions()
	slices.Sort(ended)
	if want := []string{fakeHydraLoginSessionID, "sid-1"}; !slices.Equal(ended, want) || env.sessions["session-2"] != nil {
		t.Fatalf("ended at Hydra: %v, want %v; sessions at Kratos: %v", ended, want, env.sessions)
	}
}

// The session may also have been replaced before the request, by a sign-in that
// the account settings asked for. Only the login Hydra remembers leads to it.
func TestASessionReplacedBeforeTheRequestIsEnded(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
	env.hydra.rememberedSubject = "alice"
	env.signIn("session-1", "alice", "")
	for _, sid := range []string{fakeHydraLoginSessionID, "sid-2"} {
		if err := env.store.LinkHydraSession(t.Context(), sid, idp.Account{IdentityID: "alice", SessionID: "session-1"}); err != nil {
			t.Fatal(err)
		}
	}
	env.signIn("session-2", "alice", "")
	env.load()
	env.kratosDown = "/admin/sessions/session-1"
	env.wantRefused("Kratos does not end the old session", env.accept(), fiber.StatusServiceUnavailable, "login_state_unavailable")
	env.kratosDown = ""
	env.wantAccepted("the new session", "alice", "aal1")
	if env.sessions["session-1"] != nil || env.sessions["session-2"] == nil || len(env.hydra.endedSessions()) != 0 {
		t.Fatalf("sessions at Kratos %v, ended at Hydra %v", env.sessions, env.hydra.endedSessions())
	}
	sids, err := env.store.HydraSessions(t.Context(), "session-2")
	slices.Sort(sids)
	if want := []string{fakeHydraLoginSessionID, "sid-2"}; err != nil || !slices.Equal(sids, want) {
		t.Fatalf("Hydra sessions of the new session: %v %v, want %v", sids, err, want)
	}
}

// Nobody was signed in here when the request came, but Hydra remembers somebody
// else in this browser.
func TestTheRememberedAccountIsEndedToo(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
	env.hydra.rememberedSubject = "alice"
	env.sessions["session-1"] = &kratosTestSession{identity: "alice", level: idp.FirstFactor, issued: time.Now(), signIn: time.Now()}
	for _, sid := range []string{fakeHydraLoginSessionID, "sid-2"} {
		if err := env.store.LinkHydraSession(t.Context(), sid, idp.Account{IdentityID: "alice", SessionID: "session-1"}); err != nil {
			t.Fatal(err)
		}
	}
	env.load()
	env.signIn("session-2", "bob", loginPageOf(testLoginChallenge))
	if answer := env.accept(); answer.status != fiber.StatusOK || answer.Data.RedirectTo != env.hydra.requestURL || env.hydra.called(hydraLoginAcceptCall) {
		t.Fatalf("accept = %+v, want the request to start again", answer)
	}
	ended := env.hydra.endedSessions()
	slices.Sort(ended)
	if want := []string{fakeHydraLoginSessionID, fakeHydraLoginSessionID, "sid-2"}; !slices.Equal(ended, want) || env.sessions["session-1"] != nil {
		t.Fatalf("ended at Hydra: %v, session at Kratos: %+v", ended, env.sessions["session-1"])
	}
}

func TestALoginPageBelongsToOneBrowser(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
	env.load()
	first := env.cookie
	env.signIn("session-1", "alice", "")
	for name, cookie := range map[string]string{"no cookie": "", "another cookie": "another-browser"} {
		env.cookie = cookie
		for call, answer := range map[string]loginTransactionAnswer{"login request": env.load(), "accept": env.accept(), "reject": env.reject()} {
			env.wantRefused(name+", "+call, answer, fiber.StatusForbidden, "login_other_browser")
			if answer.cookie != nil || env.hydra.called(hydraLoginRejectCall) {
				t.Errorf("%s, %s: a cookie was set, or Hydra got a reject", name, call)
			}
		}
	}
	env.session = ""
	env.now = lostAnswerGrace
	env.wantRefused("signed out, but late", env.load(), fiber.StatusForbidden, "login_other_browser")
	env.session, env.cookie = "session-1", first
	env.wantAccepted("the first browser", "alice", "aal1")
}

// The answer that sets the cookie can get lost, or lose against that of another
// page opened at the same moment. The browser is then known by its session, and
// while it has none, for as long as it takes to repeat the request.
func TestALostCookieDoesNotLoseTheLoginPage(t *testing.T) {
	for name, test := range map[string]struct {
		signedIn bool
		cookie   string
		later    time.Duration
	}{
		"signed out, the answer was lost":    {},
		"signed out, another page's cookie":  {cookie: "of-the-other-page"},
		"signed out, repeated after a while": {later: lostAnswerGrace - time.Second},
		"signed in, the answer was lost":     {signedIn: true, later: time.Hour},
		"signed in, another page's cookie":   {signedIn: true, cookie: "of-the-other-page", later: time.Hour},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
			if test.signedIn {
				env.signIn("session-1", "alice", "")
			}
			lost := env.load().cookie.Value
			env.cookie, env.now = test.cookie, test.later
			if again := env.load(); again.status != fiber.StatusOK || again.cookie == nil || again.cookie.Value == lost || (test.cookie != "" && again.cookie.Value != test.cookie) {
				t.Fatalf("the repeated request = %+v, cookie %v", again, again.cookie)
			}
			if !test.signedIn {
				env.signIn("session-1", "alice", loginPageOf(testLoginChallenge))
			}
			kept := env.cookie
			env.cookie = lost
			if test.signedIn {
				env.session = "session-2"
				env.signIn("session-2", "mallory", "")
			}
			env.wantRefused("the cookie of the lost answer", env.accept(), fiber.StatusForbidden, "login_other_browser")
			env.session, env.cookie = "session-1", kept
			env.wantAccepted("the browser goes on", "alice", "aal1")
		})
	}

	// The accept may be the first request after the loss.
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
	env.signIn("session-1", "alice", "")
	env.load()
	env.cookie = "of-the-other-page"
	env.wantAccepted("the other page's cookie", "alice", "aal1")
}

// Hydra takes many spellings of a challenge for the same request. All but its
// own are refused, or each would be another transaction.
func TestAChallengeHasOneSpelling(t *testing.T) {
	respelled := map[string]string{
		"a line break":  testLoginChallenge[:5] + "\n" + testLoginChallenge[5:],
		"stray bits":    strings.Replace(testLoginChallenge, "Q==", "R==", 1),
		"no padding":    strings.TrimRight(testLoginChallenge, "="),
		"no base64":     "lc-secret!",
		"other base64":  "bGMtc2VjcmV0+/==",
		"trailing data": testLoginChallenge + "AAAA",
	}
	for name, challenge := range respelled {
		t.Run(name, func(t *testing.T) {
			env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
			env.load()
			env.signIn("session-1", "alice", "")
			env.wantAccepted("the challenge itself", "alice", "aal1")
			env.hydra.bodies[hydraLoginAcceptCall] = nil
			body, err := json.Marshal(map[string]string{"loginChallenge": challenge})
			if err != nil {
				t.Fatal(err)
			}
			for call, answer := range map[string]loginTransactionAnswer{
				"login request":       env.call(http.MethodGet, "/login?login_challenge="+url.QueryEscape(challenge), ""),
				"accept":              env.call(http.MethodPost, "/accept", string(body)),
				"accept in the query": env.call(http.MethodPost, "/accept?login_challenge="+url.QueryEscape(challenge), ""),
				"reject":              env.call(http.MethodPost, "/reject", string(body)),
			} {
				if answer.status != fiber.StatusBadRequest || env.hydra.body(hydraLoginAcceptCall) != nil || env.hydra.called(hydraLoginRejectCall) {
					t.Errorf("%s: %+v, want 400 and nothing sent to Hydra", call, answer)
				}
			}
			env.signIn("session-1", "alice", loginPageOf(challenge))
			if transactions, records := env.db.LoginTransaction.Query().CountX(t.Context()), env.db.LoginRecord.Query().AllX(t.Context()); transactions != 1 || records[len(records)-1].TransactionID != "" {
				t.Errorf("%d transactions, sign-ins %v", transactions, records)
			}
		})
	}
	if !isHydraChallenge(testLoginChallenge) || !isHydraChallenge("0123456789abcdef0123456789abcdef") {
		t.Error("a challenge of Hydra is refused")
	}
}

// Both pages of a browser work, whichever is used first; a used one starts the
// request over instead of being accepted again.
func TestALoginPageOpenedTwice(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
	env.load()
	env.load()
	env.signIn("session-1", "alice", "")
	env.wantAccepted("the first page", "alice", "aal1")
	env.hydra.bodies[hydraLoginAcceptCall] = nil
	if answer := env.accept(); answer.status != fiber.StatusOK || answer.Data.RedirectTo != env.hydra.requestURL || env.hydra.body(hydraLoginAcceptCall) != nil {
		t.Fatalf("the second page = %+v, want the request to start again", answer)
	}
}

func TestAnAnswerThatDoesNotReachHydraCanBeRepeated(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
	env.signIn("session-1", "alice", "")
	env.hydra.failing = map[string]int{hydraLoginAcceptCall: http.StatusServiceUnavailable}
	if answer := env.accept(); answer.status != fiber.StatusServiceUnavailable {
		t.Fatalf("accept = %+v", answer)
	}
	env.hydra.failing = nil
	env.wantAccepted("the second attempt", "alice", "aal1")
}

// The same when Hydra uses up the time of the request.
func TestAnAnswerThatTakesTooLongCanBeRepeated(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
	env.load()
	transaction := env.db.LoginTransaction.Query().OnlyX(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err := env.pages.answer(ctx, &hydraLoginRequestResponse{}, idp.Transaction{ID: transaction.ID}, func(ctx context.Context) (*hydraRedirectResponse, error) {
		cancel()
		return nil, ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("answer = %v", err)
	}
	if again := env.db.LoginTransaction.GetX(t.Context(), transaction.ID); again.AnsweredAt != nil {
		t.Errorf("still answered at %v", again.AnsweredAt)
	}
}

func TestARejectedLoginCannotBeAccepted(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
	env.signIn("session-1", "alice", "")
	env.load()
	env.hydra.failing = map[string]int{hydraLoginRejectCall: http.StatusServiceUnavailable}
	if answer := env.reject(); answer.status != fiber.StatusServiceUnavailable {
		t.Fatalf("reject = %+v", answer)
	}
	env.hydra.failing = nil
	if answer := env.reject(); answer.status != fiber.StatusOK || answer.Data.RedirectTo != "https://client.example.com/next" || env.hydra.body(hydraLoginRejectCall)["error"] != "access_denied" {
		t.Fatalf("reject = %+v", answer)
	}
	if answer := env.accept(); answer.Data.RedirectTo != env.hydra.requestURL || env.hydra.called(hydraLoginAcceptCall) {
		t.Fatalf("accept after the reject = %+v", answer)
	}
	// Cancelling needs no store.
	_ = env.db.Close()
	if answer := env.reject(); answer.status != fiber.StatusOK || answer.Data.RedirectTo != "https://client.example.com/next" {
		t.Fatalf("reject without the store = %+v", answer)
	}
}

// Cancelling in a second tab must not tell the application that the login of the
// first one failed.
func TestAnAcceptedLoginCannotBeRejected(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
	env.load()
	env.signIn("session-1", "alice", "")
	env.wantAccepted("the first tab", "alice", "aal1")
	if answer := env.reject(); answer.status != fiber.StatusOK || answer.Data.RedirectTo != env.hydra.requestURL || env.hydra.called(hydraLoginRejectCall) {
		t.Fatalf("reject in the second tab = %+v, want the request to start again", answer)
	}
}

func TestHydraRemembersNoLongerThanKratos(t *testing.T) {
	for name, test := range map[string]struct {
		policy       LoginPolicy
		body         string
		remember     bool
		atMost, from float64
	}{
		"the switch":          {LoginPolicy{RememberSession: true}, `"remember":false,"rememberFor":60`, true, 24 * 3600, 24*3600 - 60},
		"the browser's limit": {LoginPolicy{}, `"remember":true,"rememberFor":60`, true, 60, 60},
		"a longer limit":      {LoginPolicy{}, `"remember":true,"rememberFor":9999999`, true, 24 * 3600, 24*3600 - 60},
		"no limit":            {LoginPolicy{}, `"remember":true,"rememberFor":0`, true, 24 * 3600, 24*3600 - 60},
		"not at all":          {LoginPolicy{}, `"remember":false`, false, 24 * 3600, 0},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLoginTransactionEnv(t, fakeHydraBrowserURL, test.policy)
			env.signIn("session-1", "alice", "")
			env.call(http.MethodPost, "/accept", `{"loginChallenge":"`+testLoginChallenge+`",`+test.body+`}`)
			body := env.hydra.body(hydraLoginAcceptCall)
			if rememberFor, _ := body["remember_for"].(float64); body["remember"] != test.remember || rememberFor > test.atMost || rememberFor < test.from {
				t.Errorf("login accept body = %v", body)
			}
		})
	}
}

func TestAMissingStoreOrKratosIsNoSignIn(t *testing.T) {
	for name, breakIt := range map[string]func(*loginTransactionEnv){
		"the store":  func(env *loginTransactionEnv) { _ = env.db.Close() },
		"the tables": func(env *loginTransactionEnv) { env.dropTables() },
		"Kratos":     func(env *loginTransactionEnv) { env.kratosDown = "/" },
	} {
		t.Run(name, func(t *testing.T) {
			env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
			env.signIn("session-1", "alice", "")
			breakIt(env)
			env.wantRefused("login request", env.load(), fiber.StatusServiceUnavailable, "login_state_unavailable")
			env.wantRefused("accept", env.accept(), fiber.StatusServiceUnavailable, "login_state_unavailable")
		})
	}
}

func (env *loginTransactionEnv) dropTables() {
	env.t.Helper()
	for _, table := range []string{"login_transactions", "login_records", "hydra_sessions", "logout_requests"} {
		if _, err := env.sql.ExecContext(env.t.Context(), "DROP TABLE "+table); err != nil {
			env.t.Fatal(err)
		}
	}
}

// Kratos refuses the session of somebody who still owes the second factor, so
// nobody is signed in.
func TestAHalfSignInIsNobody(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
	env.signIn("session-1", "alice", "")
	env.sessions["session-1"].secondFactorSet = true
	env.load()
	if transaction, _, err := env.store.Transaction(t.Context(), idp.TransactionID(testLoginChallenge)); err != nil || transaction.Original != (idp.Account{}) {
		t.Fatalf("transaction = %+v, %v", transaction, err)
	}
}

func TestSecretsAreNotStored(t *testing.T) {
	env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
	env.load()
	env.signIn("session-1", "alice", loginPageOf(testLoginChallenge))
	transactions, records := env.db.LoginTransaction.Query().AllX(t.Context()), env.db.LoginRecord.Query().AllX(t.Context())
	if len(transactions) != 1 || len(records) != 1 || records[0].TransactionID != transactions[0].ID {
		t.Fatalf("transactions %v, records %v", transactions, records)
	}
	for _, secret := range []string{testLoginChallenge, env.cookie} {
		if stored := transactions[0].String() + records[0].String(); strings.Contains(stored, secret) {
			t.Errorf("%s is stored: %s", secret, stored)
		}
	}
}

func TestLoginHook(t *testing.T) {
	good := kratosLogin{Type: "browser", ReturnTo: loginPageOf(testLoginChallenge), Method: "password", AssuranceLevel: "aal1", SessionID: kratosNoSession, AuthenticatedAt: time.Now(), IdentityID: "alice"}
	for name, test := range map[string]struct {
		token       string
		change      func(*kratosLogin)
		breakStore  bool
		status      int
		recorded    bool
		transaction string
	}{
		"a sign-in for a request":  {status: 204, recorded: true, transaction: idp.TransactionID(testLoginChallenge)},
		"any other sign-in":        {change: func(l *kratosLogin) { l.ReturnTo = "" }, status: 204, recorded: true},
		"the page of another site": {change: func(l *kratosLogin) { l.ReturnTo = strings.Replace(l.ReturnTo, "toolbox.", "evil.", 1) }, status: 204, recorded: true},
		"no challenge":             {change: func(l *kratosLogin) { l.ReturnTo = testLoginFrontendURL + "/oauth2/login" }, status: 204, recorded: true},
		"an API flow":              {change: func(l *kratosLogin) { l.Type = "api" }, status: 204},
		"no identity":              {change: func(l *kratosLogin) { l.IdentityID = "" }, status: 400},
		"an unknown level":         {change: func(l *kratosLogin) { l.AssuranceLevel = "" }, status: 400},
		"another token":            {token: "a-guess", status: 401},
		"no token":                 {token: " ", status: 401},
		"no store":                 {breakStore: true, status: 503},
	} {
		t.Run(name, func(t *testing.T) {
			env := newLoginTransactionEnv(t, fakeHydraBrowserURL, LoginPolicy{})
			login := good
			if test.change != nil {
				test.change(&login)
			}
			if test.breakStore {
				env.dropTables()
			}
			if status := env.hook(cmp.Or(test.token, testLoginHookToken), login); status != test.status {
				t.Fatalf("status %d, want %d", status, test.status)
			}
			if test.breakStore {
				return
			}
			records := env.db.LoginRecord.Query().AllX(t.Context())
			if len(records) != map[bool]int{true: 1}[test.recorded] {
				t.Fatalf("records = %v", records)
			}
			if test.recorded && (records[0].TransactionID != test.transaction || records[0].SessionID != "" || records[0].IdentityID != "alice" || records[0].Method != "password") {
				t.Errorf("record = %v, want the transaction %q", records[0], test.transaction)
			}
		})
	}

	for name, options := range map[string]LoginHookOptions{"no token": {Store: idp.NewStore(nil, false)}, "no store": {Token: testLoginHookToken}} {
		app := fiber.New()
		RegisterLoginHookRoute(app, options)
		if resp, err := app.Test(httptest.NewRequest(http.MethodPost, LoginHookPath, nil)); err != nil || resp.StatusCode != fiber.StatusNotFound {
			t.Errorf("%s: %v %v, want no route", name, resp, err)
		}
	}
}
