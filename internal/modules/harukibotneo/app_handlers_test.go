package harukibotneo

import (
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
}

func (p *fakePlatform) CheckApp(_ context.Context, _, secret string) (string, error) {
	p.calls++
	if p.err == nil && secret != appSecret {
		return "", errAppCredentials
	}
	return p.name, p.err
}

type appEnv struct {
	t        *testing.T
	app      *fiber.App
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
		DBManager:              &database.HarukiToolboxDBManager{DB: e.db, BotDB: e.bots, Redis: e.manager},
		BotRegistrationEnabled: true,
	}
	for _, name := range []string{"alice", "bob"} {
		e.db.User.Create().SetID(name).SetName(name).SetEmail(name + "@example.com").ExecX(t.Context())
	}
	e.bots.User.Create().SetBotID(aliceBot).SetOwnerUserID(aliceQQ).SetCredential("x").ExecX(t.Context())
	e.bots.User.Create().SetBotID(bobBot).SetOwnerUserID(bobQQ).SetCredential("x").ExecX(t.Context())
	h := &appHandlers{api: e.helper, platform: e.platform, egressIP: "192.0.2.1"}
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
	key := e.manager.KeyBuilder().BuildBotVerifyCodeKey(e.user, fmt.Sprint(qq))
	if err := e.manager.SetCache(e.t.Context(), key, "challenge.123456", verifyCodeTTL); err != nil {
		e.t.Fatal(err)
	}
	return e.call("POST", "/verify", fmt.Sprintf(`{"qq_number":%d,"verification_code":"123456"}`, qq))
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
	if got := e.call("POST", "/verify", `{"qq_number":100001,"verification_code":"000000"}`); got.status != fiber.StatusBadRequest {
		t.Errorf("no code was sent: %d %s", got.status, got.body)
	}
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
	e.want("again", e.register(aliceBot, "102000001"), fiber.StatusOK, "")
	if got := e.call("GET", "/apps", ""); !strings.Contains(got.body, `"bot_id":"10000001","qq_number":100001,"apps":[{"app_id":"102000001","display_name":"Bot","enabled":true`) {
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

func TestAnAppIsNotTakenWhileItIsRead(t *testing.T) {
	e := newAppEnv(t)
	owned := map[int]int64{aliceBot: aliceQQ}
	row := e.bots.BotApp.Create().SetBotID(aliceBot).SetPlatform(appPlatform).SetAppID("102000001").SaveX(t.Context())
	e.bots.BotApp.Intercept(neopg.InterceptFunc(func(next neopg.Querier) neopg.Querier {
		return neopg.QuerierFunc(func(ctx context.Context, query neopg.Query) (neopg.Value, error) {
			value, err := next.Query(ctx, query)
			row.Update().SetBotID(bobBot).ExecX(ctx) // an administrator, at this moment
			return value, err
		})
	}))
	if _, _, err := storeApp(t.Context(), e.bots, owned, aliceBot, "102000001", "x"); !errors.Is(err, errAppOfOther) {
		t.Errorf("got %v", err)
	}
}

func TestRefusedApps(t *testing.T) {
	e := newAppEnv(t)
	e.prove(aliceQQ)
	for _, body := range []string{`{`, `{"bot_id":"10000001","app_id":"102000001"}`, `{"bot_id":"10000001","app_id":"x1","app_secret":"y"}`,
		`{"bot_id":"","app_id":"1","app_secret":"y"}`, `{"bot_id":"10000001","app_id":"1","app_secret":"` + strings.Repeat("y", 129) + `"}`} {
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
	e.helper.BotRegistrationEnabled = false
	for _, got := range []appAnswer{e.register(aliceBot, "102000001"), e.call("GET", "/apps", ""), e.prove(aliceQQ)} {
		if got.status != fiber.StatusForbidden {
			t.Errorf("switched off: %d %s", got.status, got.body)
		}
	}
}
