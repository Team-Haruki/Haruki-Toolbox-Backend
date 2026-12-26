package harukibotneo

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/neopg"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/neopg/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	toolboxtest "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	goredis "github.com/redis/go-redis/v9"
)

const (
	aliceBot, bobBot = 10000001, 10000002
	aliceQQ, bobQQ   = 100001, 200002
	appSecret        = "a-secret-that-must-not-stay"
)

type fakePlatform struct {
	name  string
	err   error
	calls int
	// during happens while the platform is asked.
	during func()
}

func (p *fakePlatform) CheckApp(_ context.Context, _, secret string) (string, error) {
	p.calls++
	if p.during != nil {
		p.during()
	}
	if p.err == nil && secret != appSecret {
		return "", errAppCredentials
	}
	return p.name, p.err
}

type appEnv struct {
	t        *testing.T
	app      *fiber.App
	handlers *appHandlers
	bots     *neopg.Client
	db       *postgresql.Client
	redis    *miniredis.Miniredis
	manager  *harukiRedis.HarukiRedisManager
	platform *fakePlatform
	helper   *api.HarukiToolboxRouterHelpers
	user     string
}

func newAppEnv(t *testing.T) *appEnv {
	t.Helper()
	e := &appEnv{t: t, app: fiber.New(), redis: miniredis.RunT(t), platform: &fakePlatform{name: "Bot"}, user: "alice"}
	client := goredis.NewClient(&goredis.Options{Addr: e.redis.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	e.bots = enttest.Open(t, "sqlite3", "file:"+t.Name()+"-bots?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = e.bots.Close() })
	e.db = toolboxtest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = e.db.Close() })
	e.manager = &harukiRedis.HarukiRedisManager{Redis: client}
	e.helper = &api.HarukiToolboxRouterHelpers{
		DBManager: &database.HarukiToolboxDBManager{DB: e.db, BotDB: e.bots, Redis: e.manager},
	}
	for _, name := range []string{"alice", "bob"} {
		e.db.User.Create().SetID(name).SetName(name).SetEmail(name + "@example.com").ExecX(t.Context())
	}
	e.bots.User.Create().SetBotID(aliceBot).SetOwnerUserID(aliceQQ).SetCredential("x").ExecX(t.Context())
	e.bots.User.Create().SetBotID(bobBot).SetOwnerUserID(bobQQ).SetCredential("x").ExecX(t.Context())
	h := &appHandlers{api: e.helper, platform: e.platform, settings: Apps{Enabled: true, EgressIP: "192.0.2.1"}}
	e.handlers = h
	e.app.Use(func(c fiber.Ctx) error {
		if e.user != "" {
			c.Locals("userID", e.user)
		}
		return c.Next()
	})
	e.app.Post("/verify", h.proveOwner)
	e.app.Get("/apps", h.list)
	e.app.Post("/apps", h.register)
	return e
}

type appAnswer struct {
	status int
	header http.Header
	body   string
	data   map[string]any
}

func (e *appEnv) call(method, path, body string) appAnswer {
	e.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	resp, err := e.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var envelope struct {
		UpdatedData map[string]any `json:"updatedData"`
	}
	_ = json.Unmarshal(raw, &envelope)
	if strings.Contains(string(raw), appSecret) {
		e.t.Errorf("the answer has the secret: %s", raw)
	}
	return appAnswer{resp.StatusCode, resp.Header, string(raw), envelope.UpdatedData}
}

func (e *appEnv) register(botID int, appID string) appAnswer {
	e.t.Helper()
	return e.call("POST", "/apps", fmt.Sprintf(`{"bot_id":"%d","app_id":"%s","app_secret":"%s"}`, botID, appID, appSecret))
}

func (e *appEnv) want(what string, got appAnswer, status int, code string) appAnswer {
	e.t.Helper()
	if text, _ := got.data["code"].(string); got.status != status || text != code {
		e.t.Errorf("%s: %d %s, want %d %q", what, got.status, got.body, status, code)
	}
	return got
}

// prove enters the code from the mailbox of qq.
func (e *appEnv) prove(qq int64) appAnswer {
	e.t.Helper()
	return e.enterCode(qq, "123456")
}

// enterCode enters code while 123456 is the one in the mailbox of qq.
func (e *appEnv) enterCode(qq int64, code string) appAnswer {
	e.t.Helper()
	key := e.manager.KeyBuilder().BuildBotVerifyCodeKey(e.user, fmt.Sprint(qq))
	if err := e.manager.SetCache(e.t.Context(), key, "challenge.123456", verifyCodeTTL); err != nil {
		e.t.Fatal(err)
	}
	return e.call("POST", "/verify", fmt.Sprintf(`{"qq_number":%d,"verification_code":"%s"}`, qq, code))
}

func (e *appEnv) audits() []string {
	var lines []string
	for _, entry := range e.db.SystemLog.Query().Where(systemlog.ActionEQ("user.bot.app.register")).AllX(e.t.Context()) {
		if text := fmt.Sprint(entry.Metadata); strings.Contains(text, appSecret) {
			e.t.Errorf("the system log has the secret: %s", text)
		}
		lines = append(lines, fmt.Sprint(entry.Result, " ", entry.Metadata["reason"]))
	}
	return lines
}

func TestAppsAreForTheOwnerOfTheBot(t *testing.T) {
	e := newAppEnv(t)
	e.want("nothing proven", e.register(aliceBot, "102000001"), fiber.StatusForbidden, "bot_not_owned")
	if got := e.call("GET", "/apps", ""); got.status != fiber.StatusOK || !strings.Contains(got.body, `"bots":[]`) || got.data["egress_ip"] != "192.0.2.1" {
		t.Errorf("list: %d %s", got.status, got.body)
	}
	e.want("no number", e.call("POST", "/verify", `{"verification_code":"123456"}`), fiber.StatusBadRequest, "invalid_request")
	e.want("no code was sent", e.call("POST", "/verify", `{"qq_number":100001,"verification_code":"123456"}`), fiber.StatusBadRequest, "mail_code_invalid")
	e.want("a wrong code", e.enterCode(aliceQQ, "654321"), fiber.StatusBadRequest, "mail_code_invalid")
	e.want("nothing proven by that", e.register(aliceBot, "102000001"), fiber.StatusForbidden, "bot_not_owned")
	e.want("prove", e.prove(aliceQQ), fiber.StatusOK, "")
	e.want("the bot of somebody else", e.register(bobBot, "102000001"), fiber.StatusForbidden, "bot_not_owned")
	if e.platform.calls != 0 {
		t.Error("a secret was sent although the bot is not theirs")
	}
	added := e.want("register", e.register(aliceBot, "102000001"), fiber.StatusCreated, "")
	if added.data["app_id"] != "102000001" || added.data["display_name"] != "Bot" || added.data["enabled"] != true {
		t.Errorf("registered: %s", added.body)
	}
	e.platform.name = "New"
	e.want("again", e.register(aliceBot, "102000001"), fiber.StatusOK, "")
	if got := e.call("GET", "/apps", ""); !strings.Contains(got.body, `"bot_id":"10000001","qq_number":100001,"apps":[{"app_id":"102000001","display_name":"New","enabled":true`) {
		t.Errorf("list: %s", got.body)
	}
	if got := strings.Join(e.audits(), ", "); strings.Count(got, "success ok") != 2 || strings.Count(got, "failure bot_not_owned") != 3 {
		t.Errorf("system log: %s", got)
	}
	// The proof is for the user who entered the code, and not for ever.
	e.user = "bob"
	e.want("another user", e.register(aliceBot, "102000002"), fiber.StatusForbidden, "bot_not_owned")
	e.user = "alice"
	e.redis.FastForward(ownerProofTTL + time.Second)
	e.want("later", e.register(aliceBot, "102000002"), fiber.StatusForbidden, "bot_not_owned")
	e.user = ""
	if got := e.register(aliceBot, "102000002"); got.status != fiber.StatusUnauthorized {
		t.Errorf("no session: %d", got.status)
	}
}

func TestProofOfOneNumberDoesNotOutliveItsTime(t *testing.T) {
	e := newAppEnv(t)
	start := time.Now()
	for i, qq := range []string{"100001", "200002"} {
		if err := rememberProof(t.Context(), e.manager, "alice", qq, start.Add(time.Duration(i)*20*time.Minute)); err != nil {
			t.Fatal(err)
		}
	}
	for after, want := range map[time.Duration]int{25 * time.Minute: 2, 35 * time.Minute: 1, 55 * time.Minute: 0} {
		if bots, err := ownBots(t.Context(), e.helper.DBManager, "alice", start.Add(after)); err != nil || len(bots) != want {
			t.Errorf("after %v: %v (%v), want %d", after, bots, err, want)
		}
	}
}

func TestTheVerifiedQQOfTheAccountIsAProof(t *testing.T) {
	e := newAppEnv(t)
	link := e.db.SocialPlatformInfo.Create().SetUserID("alice").SetPlatform("qq").SetPlatformUserID("100001").SetVerified(false).SaveX(t.Context())
	e.want("not verified", e.register(aliceBot, "102000001"), fiber.StatusForbidden, "bot_not_owned")
	link.Update().SetVerified(true).SetPlatform("telegram").ExecX(t.Context())
	e.want("another platform", e.register(aliceBot, "102000001"), fiber.StatusForbidden, "bot_not_owned")
	link.Update().SetPlatform("qq").ExecX(t.Context())
	e.want("verified", e.register(aliceBot, "102000001"), fiber.StatusCreated, "")
	e.user = "bob"
	e.want("of another user", e.register(aliceBot, "102000001"), fiber.StatusForbidden, "bot_not_owned")
}

func TestAnAppStaysWithItsOwner(t *testing.T) {
	e := newAppEnv(t)
	e.user = "bob"
	e.prove(bobQQ)
	e.want("bob", e.register(bobBot, "102000001"), fiber.StatusCreated, "")
	e.user = "alice"
	e.prove(aliceQQ)
	e.want("the app of bob", e.register(aliceBot, "102000001"), fiber.StatusConflict, "app_registered_by_other")
	row := e.bots.BotApp.Query().OnlyX(t.Context())
	if row.BotID != bobBot {
		t.Fatal("the app has moved to another owner")
	}
	// Whoever has proven both numbers may move it. The name stays if it cannot be read.
	e.prove(bobQQ)
	e.platform.name = ""
	if got := e.want("both", e.register(aliceBot, "102000001"), fiber.StatusOK, ""); got.data["display_name"] != "Bot" {
		t.Errorf("moved: %s", got.body)
	}
	if row = e.bots.BotApp.Query().OnlyX(t.Context()); row.BotID != aliceBot {
		t.Error("the app has not moved")
	}
	row.Update().SetEnabled(false).ExecX(t.Context())
	e.want("disabled", e.register(aliceBot, "102000001"), fiber.StatusForbidden, "app_disabled")
	if e.bots.BotApp.Query().OnlyX(t.Context()).Enabled {
		t.Error("the owner has enabled it again")
	}
}

// What allowed the request may end while the platform is asked.
func TestAnAppIsStoredOnlyIfTheUserMayStill(t *testing.T) {
	e := newAppEnv(t)
	link := e.db.SocialPlatformInfo.Create().SetUserID("alice").SetPlatform("qq").SetPlatformUserID("100001").SetVerified(true).SaveX(t.Context())
	e.platform.during = func() { link.Update().SetVerified(false).ExecX(t.Context()) }
	e.want("the QQ is gone", e.register(aliceBot, "102000001"), fiber.StatusForbidden, "bot_not_owned")
	link.Update().SetVerified(true).ExecX(t.Context())
	e.platform.during = func() { e.db.User.UpdateOneID("alice").SetBanned(true).ExecX(t.Context()) }
	e.want("banned", e.register(aliceBot, "102000001"), fiber.StatusForbidden, "")
	if e.platform.calls != 2 || e.bots.BotApp.Query().CountX(t.Context()) != 0 {
		t.Errorf("%d checks; the app was stored", e.platform.calls)
	}
	if got := strings.Join(e.audits(), ", "); got != "failure bot_not_owned, failure user_banned" {
		t.Errorf("system log: %s", got)
	}
}

// Other requests change the app right after it was read.
func TestAnAppChangesWhileItIsRead(t *testing.T) {
	type client = *neopg.Client
	add := func(ctx context.Context, db client, bot int) {
		db.BotApp.Create().SetBotID(bot).SetPlatform(appPlatform).SetAppID("102000001").ExecX(ctx)
	}
	change := func(ctx context.Context, db client) *neopg.BotAppUpdate { return db.BotApp.Update() }
	for name, tc := range map[string]struct {
		before func(context.Context, client)
		then   func(context.Context, client)
		want   error
	}{
		"moved to another owner": {
			func(ctx context.Context, db client) { add(ctx, db, aliceBot) },
			func(ctx context.Context, db client) { change(ctx, db).SetBotID(bobBot).ExecX(ctx) }, errAppOfOther},
		"disabled": {
			func(ctx context.Context, db client) { add(ctx, db, aliceBot) },
			func(ctx context.Context, db client) { change(ctx, db).SetEnabled(false).ExecX(ctx) }, errAppDisabled},
		"moved by the same person": {
			func(ctx context.Context, db client) { add(ctx, db, 10000003) },
			func(ctx context.Context, db client) { change(ctx, db).SetBotID(aliceBot).ExecX(ctx) }, nil},
		"registered by the same person": {
			func(context.Context, client) {},
			func(ctx context.Context, db client) { add(ctx, db, aliceBot) }, nil},
		"registered by another owner": {
			func(context.Context, client) {},
			func(ctx context.Context, db client) { add(ctx, db, bobBot) }, errAppOfOther},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAppEnv(t)
			e.bots.User.Create().SetBotID(10000003).SetOwnerUserID(300003).SetCredential("x").ExecX(t.Context())
			tc.before(t.Context(), e.bots)
			reads := 0
			e.bots.BotApp.Intercept(neopg.InterceptFunc(func(next neopg.Querier) neopg.Querier {
				return neopg.QuerierFunc(func(ctx context.Context, query neopg.Query) (neopg.Value, error) {
					value, err := next.Query(ctx, query)
					if reads++; reads == 1 {
						tc.then(ctx, e.bots)
					}
					return value, err
				})
			}))
			owned := map[int]int64{aliceBot: aliceQQ, 10000003: 300003}
			row, created, err := storeApp(t.Context(), e.bots, owned, aliceBot, "102000001", "x")
			if !errors.Is(err, tc.want) || created || tc.want == nil && (row.BotID != aliceBot || row.DisplayName != "x") {
				t.Errorf("got %v, created %v, %v; want %v", row, created, err, tc.want)
			}
			if stored := e.bots.BotApp.Query().OnlyX(t.Context()); tc.want != nil && stored.DisplayName == "x" {
				t.Errorf("stored although refused: %v", stored)
			}
		})
	}
}

// Without one of the stores nobody can tell whose bot it is, or how often was
// asked: then no secret goes out and no app is stored.
func TestNoAppIsRegisteredWithoutTheStores(t *testing.T) {
	for name, tc := range map[string]struct {
		fail func(*appEnv)
		list int
	}{
		"no bot database":      {func(e *appEnv) { e.helper.DBManager.BotDB = nil }, 500},
		"bot database fails":   {func(e *appEnv) { _ = e.bots.Close() }, 500},
		"main database fails":  {func(e *appEnv) { _ = e.db.Close() }, 500},
		"Redis fails":          {func(e *appEnv) { e.redis.SetError("down") }, 500},
		"the counter is wrong": {func(e *appEnv) { _ = e.redis.Set(e.manager.KeyBuilder().BuildBotAppRateLimitUserKey("alice"), "x") }, 200},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAppEnv(t)
			e.want("prove", e.prove(aliceQQ), fiber.StatusOK, "")
			tc.fail(e)
			if got := e.call("GET", "/apps", ""); got.status != tc.list {
				t.Errorf("list: %d %s", got.status, got.body)
			}
			e.want("register", e.register(aliceBot, "102000001"), fiber.StatusInternalServerError, "")
			if e.platform.calls != 0 {
				t.Error("the platform was asked")
			}
		})
	}
}

// The credential is shown once: a proof that cannot be kept must not cost it.
func TestABotIsRegisteredAlthoughTheProofIsNotKept(t *testing.T) {
	e := newAppEnv(t)
	e.helper.BotRegistrationEnabled, e.helper.BotCredentialSignToken = true, "fixture-signing-token"
	e.app.Post("/register", handleRegister(e.helper))
	keys := e.manager.KeyBuilder()
	if err := e.redis.Set(keys.BuildBotOwnerProofKey("alice"), "x"); err != nil {
		t.Fatal(err)
	}
	if err := e.manager.SetCache(t.Context(), keys.BuildBotVerifyCodeKey("alice", "300003"), "challenge.123456", verifyCodeTTL); err != nil {
		t.Fatal(err)
	}
	if got := e.call("POST", "/register", `{"qq_number":300003,"verification_code":"123456"}`); got.status != fiber.StatusCreated || got.data["credential"] == nil {
		t.Errorf("%d %s", got.status, got.body)
	}
}

// Only the status is public.
func TestRoutesOfBotsNeedASession(t *testing.T) {
	app := fiber.New()
	RegisterHarukiBotNeoRoutes(&api.HarukiToolboxRouterHelpers{Router: app, SessionHandler: api.NewSessionHandler(nil, "")}, Apps{Enabled: true})
	e := &appEnv{t: t, app: app}
	if got := e.call("GET", "/api/haruki-bot-neo/status", ""); got.status != fiber.StatusOK || got.data["apps_enabled"] != true || got.data["enabled"] != false {
		t.Errorf("status: %d %s", got.status, got.body)
	}
	for _, route := range []string{"POST send-mail", "POST register", "POST verify", "GET apps", "POST apps"} {
		method, path, _ := strings.Cut(route, " ")
		if got := e.call(method, "/api/haruki-bot-neo/"+path, "{}"); got.status != fiber.StatusUnauthorized {
			t.Errorf("%s: %d %s", route, got.status, got.body)
		}
	}
}

// Without the proof the code would be lost and the next page show no bot.
func TestVerifyFailsIfTheProofIsNotKept(t *testing.T) {
	e := newAppEnv(t)
	// Another kind of value: only the write of the proof fails.
	if err := e.redis.Set(e.manager.KeyBuilder().BuildBotOwnerProofKey("alice"), "x"); err != nil {
		t.Fatal(err)
	}
	if got := e.prove(aliceQQ); got.status != fiber.StatusInternalServerError {
		t.Errorf("%d %s", got.status, got.body)
	}
}

// Whatever the platform answers, the secret and the token stay out of the log,
// the answers and the system log.
func TestSecretsOfAppsAreNotWritten(t *testing.T) {
	const token = "a-token-that-must-not-stay"
	var answers struct{ token, me string }
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		answer := answers.me
		if r.Method == http.MethodPost {
			answer = answers.token
		}
		_, _ = io.WriteString(w, strings.NewReplacer("BODY", string(body), "AUTH", r.Header.Get("Authorization")).Replace(answer))
	}))
	defer server.Close()
	var log bytes.Buffer
	previous := harukiLogger.DefaultLogger
	harukiLogger.SetDefaultLogger(harukiLogger.NewLogger("test", "DEBUG", &log))
	t.Cleanup(func() { harukiLogger.SetDefaultLogger(previous) })
	const good = `{"access_token":"` + token + `"}`
	for name, tc := range map[string]struct {
		token, me string
		status    int
		logged    bool
	}{
		"good":             {good, `{"username":"Bot"}`, fiber.StatusCreated, false},
		"token unreadable": {`{"access_token":"` + token + `" BODY`, "", fiber.StatusServiceUnavailable, true},
		"refused":          {`{"code":1,"message":"` + token + `","asked":BODY}`, "", fiber.StatusBadRequest, false},
		"wrong":            {`{"code":100016,"asked":BODY}`, "", fiber.StatusBadRequest, false},
		"name unreadable":  {good, `AUTH`, fiber.StatusCreated, true},
		"name refused":     {good, `{"err_code":1,"message":"AUTH"}`, fiber.StatusCreated, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := newAppEnv(t)
			platform := newQQPlatform()
			platform.url, e.handlers.platform = server.URL, platform
			answers.token, answers.me = tc.token, tc.me
			e.prove(aliceQQ)
			log.Reset()
			got := e.register(aliceBot, "102000001")
			if got.status != tc.status || strings.Contains(got.body, token) {
				t.Errorf("%d %s, want %d", got.status, got.body, tc.status)
			}
			if text := log.String(); strings.Contains(text, token) || strings.Contains(text, appSecret) || strings.Contains(text, "Bot apps:") != tc.logged {
				t.Errorf("log: %s", text)
			}
			for _, entry := range e.db.SystemLog.Query().AllX(t.Context()) {
				if text := fmt.Sprint(entry); strings.Contains(text, token) || strings.Contains(text, appSecret) {
					t.Errorf("system log: %s", text)
				}
			}
		})
	}
}

// The code mail serves both switches, registering a bot only its own.
func TestSwitchesOfBotsAndApps(t *testing.T) {
	e := newAppEnv(t)
	apps := false
	e.app.Get("/status", func(c fiber.Ctx) error { return handleGetStatus(e.helper, apps)(c) })
	e.app.Post("/mail", func(c fiber.Ctx) error {
		return sendMailHandler(e.helper, apps, func([]string, harukiSMTP.Message, string) error { return nil })(c)
	})
	e.app.Post("/register", handleRegister(e.helper))
	for _, tc := range []struct {
		bots, apps bool
		mail       int
	}{{false, false, 403}, {true, false, 200}, {false, true, 200}} {
		e.helper.BotRegistrationEnabled, apps = tc.bots, tc.apps
		if got := e.call("GET", "/status", ""); got.data["enabled"] != tc.bots || got.data["apps_enabled"] != tc.apps {
			t.Errorf("%+v: status %s", tc, got.body)
		}
		if got := e.call("POST", "/mail", `{"qq_number":100001}`); got.status != tc.mail {
			t.Errorf("%+v: mail %d %s", tc, got.status, got.body)
		}
		if got := e.call("POST", "/register", `{}`); (got.status == fiber.StatusForbidden) == tc.bots {
			t.Errorf("%+v: register %d %s", tc, got.status, got.body)
		}
	}
}

func TestRefusedApps(t *testing.T) {
	e := newAppEnv(t)
	e.prove(aliceQQ)
	for _, body := range []string{`{`, `{"bot_id":"10000001","app_id":"102000001"}`, `{"bot_id":"10000001","app_id":"x1","app_secret":"y"}`,
		`{"bot_id":"","app_id":"1","app_secret":"y"}`, `{"bot_id":"010000001","app_id":"1","app_secret":"y"}`,
		`{"bot_id":"10000001","app_id":"01","app_secret":"y"}`, `{"bot_id":"10000001","app_id":"1","app_secret":"` + strings.Repeat("y", 129) + `"}`} {
		e.want("invalid", e.call("POST", "/apps", body), fiber.StatusBadRequest, "invalid_request")
	}
	e.want("wrong secret", e.call("POST", "/apps", `{"bot_id":"10000001","app_id":"102000001","app_secret":"other"}`), fiber.StatusBadRequest, "app_credentials_invalid")
	e.platform.err = platformRefusal{40023002}
	if got := e.want("refused", e.register(aliceBot, "102000001"), fiber.StatusBadRequest, "app_check_refused"); got.data["platform_code"] != 40023002.0 {
		t.Errorf("refused: %s", got.body)
	}
	e.platform.err = errPlatformUnavailable
	e.want("no answer", e.register(aliceBot, "102000001"), fiber.StatusServiceUnavailable, "app_check_unavailable")
	e.platform.err = nil
	e.want("good", e.register(aliceBot, "102000001"), fiber.StatusCreated, "")
	e.want("good", e.register(aliceBot, "102000002"), fiber.StatusCreated, "")
	if got := e.want("too often", e.register(aliceBot, "102000003"), fiber.StatusTooManyRequests, "rate_limited"); got.header.Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	if e.platform.calls != appActorLimit {
		t.Errorf("%d checks, want %d", e.platform.calls, appActorLimit)
	}
	e.audits()
	e.handlers.settings.Enabled = false
	e.helper.BotRegistrationEnabled = true // is about new bots
	for _, got := range []appAnswer{e.register(aliceBot, "102000001"), e.call("GET", "/apps", ""), e.prove(aliceQQ)} {
		if got.status != fiber.StatusForbidden {
			t.Errorf("switched off: %d %s", got.status, got.body)
		}
	}
}
