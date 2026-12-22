package oauth2

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	json "encoding/json/v2"
	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	goredis "github.com/redis/go-redis/v9"
)

// loginFreshnessEnv runs the login request endpoints with a fake Hydra, a fake
// Kratos admin API holding one session, and miniredis.
type loginFreshnessEnv struct {
	t     *testing.T
	app   *fiber.App
	hydra *fakeHydraAdmin
	redis *miniredis.Miniredis

	mu              sync.Mutex
	authenticatedAt time.Time // of the Kratos session; zero: the session is gone
}

func newLoginFreshnessEnv(t *testing.T, requestURL string, policy LoginPolicy) *loginFreshnessEnv {
	t.Helper()
	env := &loginFreshnessEnv{t: t, hydra: &fakeHydraAdmin{requestURL: requestURL}, redis: miniredis.RunT(t)}
	hydraConfig := env.hydra.start(t)

	kratos := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		defer env.mu.Unlock()
		if r.URL.Path != "/admin/sessions/session-1" || env.authenticatedAt.IsZero() {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, map[string]any{
			"id": "session-1", "active": true,
			"expires_at":       time.Now().Add(time.Hour).UTC().Format(time.RFC3339Nano),
			"authenticated_at": env.authenticatedAt.UTC().Format(time.RFC3339Nano),
			"identity":         map[string]any{"id": "kratos-1"},
		})
	}))
	t.Cleanup(kratos.Close)

	client := goredis.NewClient(&goredis.Options{Addr: env.redis.Addr(), MaxRetries: -1})
	t.Cleanup(func() { _ = client.Close() })
	sessions := harukiAPIHelper.NewSessionHandler(client, "")
	sessions.ConfigureIdentityProvider("kratos", kratos.URL, kratos.URL, "", "", true, true, time.Second, nil)
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{
		DBManager:      &database.HarukiToolboxDBManager{Redis: &harukiRedis.HarukiRedisManager{Redis: client}},
		SessionHandler: sessions,
	}
	freshness := loginFreshness{apiHelper: helper, enforce: policy.EnforceFreshLogin}
	env.app = fiber.New(fiber.Config{JSONEncoder: jsoncodec.Marshal, JSONDecoder: jsoncodec.Unmarshal})
	env.app.Get("/login", handleHydraGetLoginRequest(hydraConfig, freshness))
	env.app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "u-1")
		c.Locals("identityID", "kratos-1")
		c.Locals("kratosSessionID", "session-1")
		return c.Next()
	})
	env.app.Post("/accept", handleHydraAcceptLogin(hydraConfig, freshness, policy.RememberSession))
	return env
}

func (env *loginFreshnessEnv) signIn(at time.Time) {
	env.mu.Lock()
	defer env.mu.Unlock()
	env.authenticatedAt = at
}

// loginAnswer reads the envelope by its wire names.
type loginAnswer struct {
	status int
	Data   struct {
		Code               string     `json:"code"`
		Challenge          string     `json:"challenge"`
		RedirectTo         string     `json:"redirect_to"`
		FreshLoginRequired *bool      `json:"fresh_login_required"`
		FreshLoginAfter    *time.Time `json:"fresh_login_after"`
	} `json:"updatedData"`
}

func (env *loginFreshnessEnv) call(method, path, body string) loginAnswer {
	env.t.Helper()
	resp := doGenericOAuth2Request(env.t, env.app, method, path, body)
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	answer := loginAnswer{status: resp.StatusCode}
	if err := json.Unmarshal(raw, &answer); err != nil {
		env.t.Fatalf("%s %s: %v: %s", method, path, err, raw)
	}
	return answer
}

func (env *loginFreshnessEnv) load() loginAnswer {
	return env.call(http.MethodGet, "/login?login_challenge=lc-secret", "")
}

func (env *loginFreshnessEnv) accept() loginAnswer {
	// The browser claims whatever it likes; none of it counts.
	return env.call(http.MethodPost, "/accept", `{"loginChallenge":"lc-secret","authenticated_at":"2099-01-01T00:00:00Z","acr":"aal2"}`)
}

func (env *loginFreshnessEnv) wantRefused(what string) {
	env.t.Helper()
	answer := env.accept()
	if answer.status != fiber.StatusForbidden || answer.Data.Code != "fresh_login_required" || answer.Data.FreshLoginAfter == nil {
		env.t.Fatalf("%s: accept = %+v, want 403 fresh_login_required", what, answer)
	}
	if env.hydra.called(hydraLoginAcceptCall) {
		env.t.Fatalf("%s: Hydra got an accept", what)
	}
}

func (env *loginFreshnessEnv) wantAccepted(what string) {
	env.t.Helper()
	answer := env.accept()
	if answer.status != fiber.StatusOK || answer.Data.RedirectTo == "" || !env.hydra.called(hydraLoginAcceptCall) {
		env.t.Fatalf("%s: accept = %+v, want it accepted", what, answer)
	}
	if _, ok := env.hydra.body(hydraLoginAcceptCall)["acr"]; ok {
		env.t.Fatalf("%s: an acr was sent", what)
	}
}

func TestPromptLoginNeedsASignInAfterTheRequest(t *testing.T) {
	for _, prompt := range []string{"prompt=login", "prompt=consent+login", "prompt=login&max_age=86400", "max_age=0"} {
		t.Run(prompt, func(t *testing.T) {
			env := newLoginFreshnessEnv(t, fakeHydraBrowserURL+"&"+prompt, LoginPolicy{EnforceFreshLogin: true})
			env.signIn(time.Now().Add(-10 * time.Second))
			first := env.load()
			if first.status != fiber.StatusOK || first.Data.Challenge != "lc-secret" || first.Data.FreshLoginRequired == nil || !*first.Data.FreshLoginRequired || first.Data.FreshLoginAfter == nil {
				t.Fatalf("login request = %+v", first)
			}
			env.wantRefused("signed in before the request")
			// Loading the page again must not move the limit past a new sign-in.
			env.signIn(time.Now())
			if again := env.load(); !again.Data.FreshLoginAfter.Equal(*first.Data.FreshLoginAfter) {
				t.Fatalf("fresh_login_after moved from %v to %v", first.Data.FreshLoginAfter, again.Data.FreshLoginAfter)
			}
			env.wantAccepted("signed in after the request")
		})
	}
}

// A page that skips loading the request costs a sign-in, never lets one off.
func TestAcceptWithoutLoadingTheRequestStartsTheClock(t *testing.T) {
	env := newLoginFreshnessEnv(t, fakeHydraBrowserURL+"&prompt=login", LoginPolicy{EnforceFreshLogin: true})
	env.signIn(time.Now().Add(-10 * time.Second))
	env.wantRefused("first sight at the accept")
	env.signIn(time.Now())
	env.wantAccepted("signed in after the refusal")
}

func TestMaxAgeAcceptsARecentSignIn(t *testing.T) {
	env := newLoginFreshnessEnv(t, fakeHydraBrowserURL+"&max_age=300", LoginPolicy{EnforceFreshLogin: true})
	env.signIn(time.Now().Add(-10 * time.Minute))
	env.load()
	env.wantRefused("older than max_age")
	env.signIn(time.Now().Add(-time.Minute))
	env.wantAccepted("within max_age")
}

func TestPlainLoginsAndTheSwitchedOffCheckNeedNoKratos(t *testing.T) {
	for name, env := range map[string]*loginFreshnessEnv{
		"nothing demanded":  newLoginFreshnessEnv(t, fakeHydraBrowserURL, LoginPolicy{EnforceFreshLogin: true}),
		"malformed max_age": newLoginFreshnessEnv(t, fakeHydraBrowserURL+"&max_age=soon", LoginPolicy{EnforceFreshLogin: true}),
		"switched off":      newLoginFreshnessEnv(t, fakeHydraBrowserURL+"&prompt=login", LoginPolicy{}),
	} {
		t.Run(name, func(t *testing.T) {
			env.t = t
			env.redis.Close()
			if answer := env.load(); answer.status != fiber.StatusOK || answer.Data.FreshLoginRequired == nil || *answer.Data.FreshLoginRequired || answer.Data.FreshLoginAfter != nil {
				t.Fatalf("login request = %+v", answer)
			}
			env.wantAccepted(name)
		})
	}
}

func TestUnknownSignInTimeIsNotAccepted(t *testing.T) {
	env := newLoginFreshnessEnv(t, fakeHydraBrowserURL+"&prompt=login", LoginPolicy{EnforceFreshLogin: true})
	env.load()
	check := func(what string) {
		t.Helper()
		if answer := env.accept(); answer.status != fiber.StatusServiceUnavailable || answer.Data.Code != "fresh_login_check_unavailable" || env.hydra.called(hydraLoginAcceptCall) {
			t.Fatalf("%s: accept = %+v", what, answer)
		}
	}
	check("Kratos does not know the session")
	env.signIn(time.Now())
	env.redis.Close()
	check("Redis is down")
}

// prompt=none forbids a page, so the client gets the OpenID Connect error.
func TestStaleSessionWithPromptNoneAnswersTheClient(t *testing.T) {
	env := newLoginFreshnessEnv(t, fakeHydraBrowserURL+"&prompt=none&max_age=60", LoginPolicy{EnforceFreshLogin: true})
	env.signIn(time.Now().Add(-time.Hour))
	if answer := env.accept(); answer.status != fiber.StatusOK || answer.Data.RedirectTo == "" {
		t.Fatalf("accept = %+v, want a redirect", answer)
	}
	if env.hydra.called(hydraLoginAcceptCall) || env.hydra.body(hydraLoginRejectCall)["error"] != "login_required" {
		t.Fatalf("Hydra calls: accept %v, reject %v", env.hydra.called(hydraLoginAcceptCall), env.hydra.body(hydraLoginRejectCall))
	}
}

func TestRememberPolicyOverridesTheBrowser(t *testing.T) {
	env := newLoginFreshnessEnv(t, fakeHydraBrowserURL, LoginPolicy{RememberSession: true})
	env.call(http.MethodPost, "/accept", `{"loginChallenge":"lc","remember":false,"rememberFor":60}`)
	if body := env.hydra.body(hydraLoginAcceptCall); body["remember"] != true || body["remember_for"] != float64(0) {
		t.Fatalf("login accept body = %v", body)
	}
}

// Hydra would restart such a request with prompt=login and so invent a demand
// for a fresh sign-in.
func TestAnotherUsersRememberedLoginIsEnded(t *testing.T) {
	env := newLoginFreshnessEnv(t, fakeHydraBrowserURL, LoginPolicy{EnforceFreshLogin: true, RememberSession: true})
	env.hydra.rememberedSubject = "kratos-other"
	if answer := env.accept(); answer.status != fiber.StatusOK || answer.Data.RedirectTo != fakeHydraBrowserURL {
		t.Fatalf("accept = %+v, want the original request", answer)
	}
	if ended := env.hydra.endedSessions(); !slices.Equal(ended, []string{fakeHydraLoginSessionID}) || env.hydra.called(hydraLoginAcceptCall) {
		t.Fatal("the remembered login was not ended, or was accepted")
	}
	env.hydra.rememberedSubject = "kratos-1"
	env.wantAccepted("the same user")
}

func TestLoginChallengeIsNotStoredInRedis(t *testing.T) {
	env := newLoginFreshnessEnv(t, fakeHydraBrowserURL+"&prompt=login", LoginPolicy{EnforceFreshLogin: true})
	env.load()
	keys := env.redis.Keys()
	if len(keys) != 1 || strings.Contains(keys[0], "lc-secret") {
		t.Fatalf("keys = %v", keys)
	}
	if ttl := env.redis.TTL(keys[0]); ttl <= 0 || ttl > loginSeenTTL {
		t.Fatalf("ttl = %v", ttl)
	}
}

func TestParseLoginDemand(t *testing.T) {
	for query, want := range map[string]struct {
		login, none, fresh bool
	}{
		"":                                       {},
		"prompt=":                                {},
		"prompt=consent":                         {},
		"prompt=xlogin":                          {},
		"prompt=" + url.QueryEscape("  login  "): {login: true, fresh: true},
		"prompt=none":                            {none: true},
		"max_age=-1":                             {},
		"max_age=99999999999999999999":           {},
		"max_age=9223372036":                     {fresh: true},
		"state=prompt%3Dlogin":                   {},
	} {
		demand := parseLoginDemand("https://hydra.example.com/oauth2/auth?" + query)
		if demand.login != want.login || demand.none != want.none || demand.fresh() != want.fresh {
			t.Errorf("%q: %+v", query, demand)
		}
	}
}
