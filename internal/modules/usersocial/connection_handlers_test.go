package usersocial

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig/runtimeconfigtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/connection"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"entgo.io/ent"
	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
	goredis "github.com/redis/go-redis/v9"
)

const (
	owner   = "owner"
	botUser = "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd_102000001"
)

var dbSeq atomic.Int64

type env struct {
	t        *testing.T
	db       *postgresql.Client
	app      *fiber.App
	helper   *api.HarukiToolboxRouterHelpers
	handlers *connectionHandlers
	requests connections.Requests
	redis    *redis.HarukiRedisManager
	session  string // the email address of the session
	verified bool   // that address
}

func newEnv(t *testing.T, mode string) *env {
	t.Helper()
	db := enttest.Open(t, "sqlite3", fmt.Sprintf("file:userconnections-%d?mode=memory&cache=shared&_fk=1", dbSeq.Add(1)))
	t.Cleanup(func() { _ = db.Close() })
	client := goredis.NewClient(&goredis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	manager := &redis.HarukiRedisManager{Redis: client}
	requests, err := connections.NewRequests(manager)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, db: db, app: fiber.New(), requests: requests, redis: manager, verified: true}
	e.helper = &api.HarukiToolboxRouterHelpers{
		DBManager:     &database.HarukiToolboxDBManager{DB: db, Redis: manager},
		RuntimeConfig: runtimeconfig.New(runtimeconfig.Snapshot{Connections: runtimeconfig.Connections{Mode: mode}}, nil),
	}
	h := &connectionHandlers{api: e.helper}
	e.handlers = h
	h.register(e.app.Group("/api/user/:toolbox_user_id/connections", func(c fiber.Ctx) error {
		c.Locals("userID", owner)
		c.Locals("emailVerified", e.verified)
		c.Locals("kratosSessionEmail", e.session)
		return c.Next()
	}, h.loadPolicy))
	db.User.Create().SetID(owner).SetName(owner).SetEmail("owner@example.com").ExecX(t.Context())
	for _, id := range []string{"1001", "1002"} {
		db.GameAccountBinding.Create().SetServer("jp").SetGameUserID(id).SetVerified(true).SetUserID(owner).ExecX(t.Context())
	}
	return e
}

type answer struct {
	status int
	body   string
	data   map[string]any
}

func (e *env) call(method, path string, body string) answer {
	e.t.Helper()
	req := httptest.NewRequest(method, "/api/user/"+owner+"/connections"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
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
	return answer{resp.StatusCode, string(raw), envelope.UpdatedData}
}

func (e *env) want(what string, got answer, status int, code string) answer {
	e.t.Helper()
	if found, _ := got.data["code"].(string); got.status != status || (status != fiber.StatusOK && found != code) {
		e.t.Fatalf("%s: %d %s, want %d %s", what, got.status, got.body, status, code)
	}
	return got
}

func (e *env) items() []any {
	e.t.Helper()
	items, _ := e.want("list", e.call("GET", "/", ""), fiber.StatusOK, "").data["items"].([]any)
	return items
}

func (e *env) claim(code string) string {
	e.t.Helper()
	normalized, _ := connections.NormalizeCode(code)
	number, _, err := e.requests.Claim(e.t.Context(), normalized, connections.Subject{
		Identity: connections.Identity{Platform: connections.PlatformQQBot, PlatformUserID: botUser},
		BotID:    "7", DisplayName: "Bot", IdentityGroup: "qqbot:102000001", Source: connections.SourceLinkCode,
	}, true)
	if err != nil {
		e.t.Fatal(err)
	}
	return number
}

func TestConnectABotUserWithACode(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	const choice = `"accountScope":"selected","accounts":[{"server":"jp","gameUserId":"1001"}],"dataTypes":["suite"]`
	confirm := func(number, choice string) answer {
		return e.call("POST", "/link-requests/current/confirm", `{"confirmNumber":"`+number+`",`+choice+`}`)
	}
	e.want("no request", confirm("0000", choice), fiber.StatusNotFound, "link_request_not_found")
	if got := e.call("GET", "/link-requests/current", ""); got.data["status"] != "none" {
		t.Errorf("status: %s", got.body)
	}
	code, _ := e.want("create", e.call("POST", "/link-requests", ""), fiber.StatusOK, "").data["code"].(string)
	e.want("not sent yet", confirm("0000", choice), fiber.StatusConflict, "link_request_not_claimed")
	number := e.claim(code)
	current := e.call("GET", "/link-requests/current", "")
	if current.data["status"] != "claimed" || current.data["displayName"] != "Bot" || current.data["inGroup"] != true || current.data["previous"] != nil || strings.Contains(current.body, number) {
		t.Errorf("current: %s", current.body)
	}
	wrong := "0000"
	if number == wrong {
		wrong = "0001"
	}
	if got := e.want("wrong number", confirm(wrong, choice), fiber.StatusBadRequest, "confirm_number_wrong"); got.data["attemptsLeft"] != 2.0 {
		t.Errorf("wrong number: %s", got.body)
	}
	// A choice that cannot be stored takes none of the tries.
	e.want("no accounts", confirm(number, `"accountScope":"selected","dataTypes":["suite"]`), fiber.StatusBadRequest, "invalid_request")
	e.want("no scope", confirm(number, `"dataTypes":["suite"]`), fiber.StatusBadRequest, "invalid_request")
	e.want("account of somebody else", confirm(number, `"accountScope":"selected","accounts":[{"server":"jp","gameUserId":"2001"}],"dataTypes":["suite"]`), fiber.StatusBadRequest, "account_not_owned")
	got := e.want("confirm", confirm(number, choice), fiber.StatusOK, "")
	if got.data["source"] != "link_code" || got.data["status"] != "active" || got.data["allowListAccounts"] != true || got.data["platformUserId"] != botUser {
		t.Errorf("connection: %s", got.body)
	}
	e.want("again", confirm(number, choice), fiber.StatusNotFound, "link_request_not_found")

	code, _ = e.call("POST", "/link-requests", "").data["code"].(string)
	e.claim(code)
	if previous, _ := e.call("GET", "/link-requests/current", "").data["previous"].(map[string]any); previous["accountScope"] != "selected" ||
		previous["id"] != got.data["id"] || previous["allowListAccounts"] != true {
		t.Errorf("the choice from before is missing: %v", previous)
	}
	for _, left := range []float64{2, 1, 0} {
		if got := confirm("12345", choice); got.data["attemptsLeft"] != left {
			t.Errorf("%s, want %v tries", got.body, left)
		}
	}
	e.want("guessed too often", confirm(number, choice), fiber.StatusNotFound, "link_request_not_found")
	if got := e.call("GET", "/link-requests/current", ""); got.data["status"] != "cancelled" || got.data["cancelReason"] != "wrong_number" || strings.Contains(got.body, "expiresAt") {
		t.Errorf("after that: %s", got.body)
	}
	code, _ = e.call("POST", "/link-requests", "").data["code"].(string)
	e.claim(code)
	normalized, _ := connections.NormalizeCode(code)
	other := connections.Subject{Identity: connections.Identity{Platform: connections.PlatformQQBot, PlatformUserID: "somebody-else"}}
	if _, _, err := e.requests.Claim(t.Context(), normalized, other, true); err != connections.ErrCodeUsed {
		t.Fatal(err)
	}
	if got := e.call("GET", "/link-requests/current", ""); got.data["status"] != "cancelled" || got.data["cancelReason"] != "code_reused" {
		t.Errorf("the code of two people: %s", got.body)
	}

	for _, entry := range e.db.SystemLog.Query().AllX(t.Context()) {
		if text := fmt.Sprint(entry.Metadata); strings.Contains(text, botUser) || strings.Contains(text, number) {
			t.Errorf("the system log says too much: %s", text)
		}
	}
}

// Connecting again must not open what the user has closed.
func TestBotsAtOtherApps(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	if got := e.call("GET", "/", ""); !strings.Contains(got.body, `"bots":{}`) {
		t.Errorf("without bots: %s", got.body)
	}
	if got := e.want("issue", e.call("POST", "/link-requests", ""), fiber.StatusOK, ""); got.data["telegramUrl"] != nil {
		t.Errorf("a link without a bot: %s", got.body)
	}
	bots, err := NewBotLinks("haruki_bot", "https://discord.com/oauth2/authorize?client_id=1")
	if err != nil {
		t.Fatal(err)
	}
	e.handlers.bots = bots
	want := map[string]any{"telegram": map[string]any{"url": "https://t.me/haruki_bot"}, "discord": map[string]any{"url": "https://discord.com/oauth2/authorize?client_id=1"}}
	if got := e.call("GET", "/", "").data["bots"]; !reflect.DeepEqual(got, want) {
		t.Errorf("bots: %v", got)
	}
	issued := e.want("issue", e.call("POST", "/link-requests", ""), fiber.StatusOK, "")
	code := issued.data["code"].(string)
	if issued.data["telegramUrl"] != "https://t.me/haruki_bot?start="+code {
		t.Errorf("link: %s", issued.body)
	}
	normalized, _ := connections.NormalizeCode(code)
	number, _, err := e.requests.Claim(t.Context(), normalized, connections.Subject{
		Identity: connections.Identity{Platform: connections.PlatformTelegram, PlatformUserID: "42"},
		BotID:    "8", DisplayName: "Bot", IdentityGroup: "telegram:1", Source: connections.SourceLinkCode,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	if got := e.call("GET", "/link-requests/current", ""); got.data["platform"] != "telegram" {
		t.Errorf("claimed: %s", got.body)
	}
	// A page that does not ask for the consent uses up no try, however often.
	for range 5 {
		e.want("without consent", e.call("POST", "/link-requests/current/confirm", `{"confirmNumber":"x","accountScope":"all","dataTypes":["suite"]}`), fiber.StatusBadRequest, "abroad_consent_required")
	}
	e.want("consent refused", e.call("POST", "/link-requests/current/confirm", `{"confirmNumber":"`+number+`","abroadConsent":false,"accountScope":"all","dataTypes":["suite"]}`), fiber.StatusBadRequest, "abroad_consent_required")
	got := e.want("confirm", e.call("POST", "/link-requests/current/confirm", `{"confirmNumber":"`+number+`","abroadConsent":true,"accountScope":"all","dataTypes":["suite","mysekai"]}`), fiber.StatusOK, "")
	if at := e.db.Connection.Query().OnlyX(t.Context()).AbroadConsentAt; at == nil || time.Since(*at) > time.Minute {
		t.Errorf("consent: %v", at)
	}
	if logs := e.db.SystemLog.Query().Where(systemlog.ActionEQ("user.connection.connect"), systemlog.ResultEQ("success")).AllX(t.Context()); len(logs) != 1 || logs[0].Metadata["abroadConsent"] != true {
		t.Errorf("audit: %v", logs)
	}
	if got.data["platform"] != "telegram" || got.data["source"] != "link_code" {
		t.Errorf("item: %s", got.body)
	}
	if got := e.call("GET", "/", ""); got.data["qqFeaturesEnabled"] != false {
		t.Errorf("a user of Telegram counts as a QQ account: %s", got.body)
	}
}

// The names of the bots are not public while only some users try connections.
func TestBotsAreNamedOnlyToThoseWhoCanConnectThem(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsTrial)
	bots, err := NewBotLinks("haruki_bot", "https://discord.com/x")
	if err != nil {
		t.Fatal(err)
	}
	e.handlers.bots = bots
	if got := e.call("GET", "/", ""); got.status != fiber.StatusOK || !strings.Contains(got.body, `"bots":{}`) || strings.Contains(got.body, "haruki_bot") {
		t.Errorf("%d %s", got.status, got.body)
	}
}

func TestBotLinksAreChecked(t *testing.T) {
	for _, bad := range [][2]string{{"@haruki", ""}, {"abc", ""}, {"haruki/x", ""}, {"", "http://discord.com/x"}, {"", "https://discord.com.example.com/"}, {"", "https://a@discord.com/"}, {"", "javascript:alert(1)"}} {
		if links, err := NewBotLinks(bad[0], bad[1]); err == nil || links != (BotLinks{}) {
			t.Errorf("%q: %+v %v", bad, links, err)
		}
	}
}

func TestConnectingAgainKeepsWhatIsNotSaid(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	const choice = `"accountScope":"all","dataTypes":["suite"]`
	again := func(more string) answer {
		t.Helper()
		code, _ := e.call("POST", "/link-requests", "").data["code"].(string)
		number := e.claim(code)
		return e.want("connect", e.call("POST", "/link-requests/current/confirm", `{"confirmNumber":"`+number+`",`+choice+more+`}`), fiber.StatusOK, "")
	}
	check := func(what string, got answer, listed bool, note string) {
		t.Helper()
		if got.data["allowListAccounts"] != listed || got.data["note"] != note {
			t.Errorf("%s: %s", what, got.body)
		}
	}
	// An older grant says nothing about codes, which may list the accounts.
	e.db.AuthorizeSocialPlatformInfo.Create().SetUserID(owner).SetPlatform("qqbot").SetPlatformUserID(botUser).SetPlatformID(1).SetComment("old").ExecX(t.Context())
	check("after an older grant", again(""), true, "old")
	check("closed", again(`,"allowListAccounts":false,"note":"mine"`), false, "mine")
	check("not said", again(""), false, "mine")
	check("said", again(`,"allowListAccounts":true,"note":""`), true, "")

	qq := func(more string) answer {
		t.Helper()
		return e.want("QQ", e.call("POST", "/qq", `{"qq":"123456789",`+choice+more+`}`), fiber.StatusOK, "")
	}
	check("a new number", qq(""), false, "")
	check("opened", qq(`,"allowListAccounts":true,"note":"friend"`), true, "friend")
	check("not said", qq(""), true, "friend")
}

func TestQQNumbers(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	const all = `"accountScope":"all","dataTypes":["suite","mysekai"]`
	for _, number := range []string{"", "1234", "012345", "12345x", "123456789012"} {
		e.want("invalid "+number, e.call("POST", "/qq", `{"qq":"`+number+`",`+all+`}`), fiber.StatusBadRequest, "invalid_qq")
	}
	e.want("nothing chosen", e.call("POST", "/qq", `{"qq":"123456789"}`), fiber.StatusBadRequest, "invalid_request")
	added := e.want("add", e.call("POST", "/qq", `{"qq":" 123456789 ",`+all+`,"note":" friend "}`), fiber.StatusOK, "")
	id, _ := added.data["id"].(string)
	if added.data["source"] != "qq_input" || added.data["allowListAccounts"] != false || added.data["note"] != "friend" {
		t.Errorf("added: %s", added.body)
	}
	changed := e.want("change", e.call("PATCH", "/"+id, `{"accountScope":"selected","accounts":[{"server":"jp","gameUserId":"1002"}]}`), fiber.StatusOK, "")
	if changed.data["id"] != id || changed.data["note"] != "friend" || changed.data["confirmedAt"] != added.data["confirmedAt"] || len(changed.data["accounts"].([]any)) != 1 {
		t.Errorf("changed: %s", changed.body)
	}
	e.db.GameAccountBinding.Delete().ExecX(t.Context())
	if got := e.want("a note when the accounts have gone", e.call("PATCH", "/"+id, `{"note":"x"}`), fiber.StatusOK, ""); got.data["accountScope"] != "selected" {
		t.Errorf("a connection without accounts opens more: %s", got.body)
	}
	e.want("unknown", e.call("PATCH", "/c999", `{"note":"x"}`), fiber.StatusNotFound, "connection_not_found")

	e.verified = false
	e.want("address not verified", e.call("POST", "/qq", `{"qq":"123456789",`+all+`}`), fiber.StatusForbidden, "email_not_verified")
	e.want("address not verified", e.call("PATCH", "/"+id, `{"note":"y"}`), fiber.StatusForbidden, "email_not_verified")
	if got := e.want("end", e.call("DELETE", "/"+id, ""), fiber.StatusOK, ""); got.data["qqFeaturesEnabled"] != false {
		t.Errorf("end: %s", got.body)
	}
	e.want("ended", e.call("DELETE", "/"+id, ""), fiber.StatusNotFound, "connection_not_found")
	if items := e.items(); len(items) != 0 {
		t.Errorf("left: %v", items)
	}
}

func TestVerifyAQQNumberByMail(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	const number = "123456789"
	challenge := func() {
		t.Helper()
		key := e.redis.KeyBuilder().BuildOwnedEmailVerifyKey(owner, number+"@qq.com")
		if err := e.redis.Redis.Set(t.Context(), key, "generation:654321", time.Minute).Err(); err != nil {
			t.Fatal(err)
		}
	}
	challenge()
	if got := e.call("POST", "/qq/verify", `{"qq":"`+number+`","oneTimePassword":"000000"}`); got.status == fiber.StatusOK {
		t.Fatalf("a wrong code: %s", got.body)
	}
	e.want("type it first", e.call("POST", "/qq", `{"qq":"`+number+`","accountScope":"selected","accounts":[{"server":"jp","gameUserId":"1001"}],"dataTypes":["suite"]}`), fiber.StatusOK, "")
	got := e.want("verify", e.call("POST", "/qq/verify", `{"qq":"`+number+`","oneTimePassword":"654321"}`), fiber.StatusOK, "")
	if got.data["source"] != "qq_mail" || got.data["accountScope"] != "selected" || got.data["allowListAccounts"] != true {
		t.Errorf("verified: %s", got.body)
	}
	if list := e.call("GET", "/", ""); list.data["qqFeaturesEnabled"] != true {
		t.Errorf("list: %s", list.body)
	}
	// Somebody else has the number: the code is good, the number is not free.
	e.db.User.Create().SetID("other").SetName("other").SetEmail("other@example.com").ExecX(t.Context())
	e.db.Connection.Delete().ExecX(t.Context())
	e.db.SocialPlatformInfo.Create().SetPlatform("qq").SetPlatformUserID(number).SetVerified(true).SetUserSocialPlatformInfo("other").ExecX(t.Context())
	challenge()
	e.want("taken", e.call("POST", "/qq/verify", `{"qq":"`+number+`","oneTimePassword":"654321"}`), fiber.StatusConflict, "qq_verified_by_other")
}

func TestGrantsFromBefore(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	e.db.SocialPlatformInfo.Create().SetPlatform("qq").SetPlatformUserID("100000").SetVerified(true).SetUserSocialPlatformInfo(owner).ExecX(t.Context())
	e.db.AuthorizeSocialPlatformInfo.Create().SetUserID(owner).SetPlatform("qqbot").SetPlatformUserID(botUser).SetPlatformID(1).ExecX(t.Context())
	items := e.items()
	if len(items) != 2 {
		t.Fatalf("%v", items)
	}
	own, bot := items[0].(map[string]any), items[1].(map[string]any)
	if own["source"] != "qq_mail" || bot["status"] != "needsMigration" {
		t.Errorf("%v", items)
	}
	e.want("only the bot user can bring it over", e.call("PATCH", "/"+bot["id"].(string), `{"note":"x"}`), fiber.StatusBadRequest, "invalid_request")
	got := e.want("narrow the own QQ", e.call("PATCH", "/"+own["id"].(string), `{"dataTypes":["suite"]}`), fiber.StatusOK, "")
	if got.data["source"] != "qq_mail" || got.data["accountScope"] != "all" || e.db.SocialPlatformInfo.Query().CountX(t.Context()) != 0 {
		t.Errorf("%s", got.body)
	}
	e.want("end the grant", e.call("DELETE", "/"+bot["id"].(string), ""), fiber.StatusOK, "")
	if n := e.db.AuthorizeSocialPlatformInfo.Query().CountX(t.Context()); n != 0 {
		t.Errorf("%d grants are left", n)
	}
}

func TestSwitchedOff(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsTrial) // for nobody
	if got := e.want("list", e.call("GET", "/", ""), fiber.StatusOK, ""); got.data["enabled"] != false || len(got.data["items"].([]any)) != 0 {
		t.Errorf("list: %s", got.body)
	}
	for _, route := range []string{"POST /link-requests", "GET /link-requests/current", "DELETE /link-requests/current", "POST /link-requests/current/confirm",
		"POST /qq", "POST /qq/send-code", "POST /qq/verify", "PATCH /c1", "DELETE /c1"} {
		method, path, _ := strings.Cut(route, " ")
		e.want(route, e.call(method, path, "{}"), fiber.StatusForbidden, "connections_not_enabled")
	}
}

func TestBannedWhileWaiting(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	e.db.User.UpdateOneID(owner).SetBanned(true).ExecX(t.Context())
	if got := e.call("POST", "/qq", `{"qq":"123456789","accountScope":"all","dataTypes":["suite"]}`); got.status != fiber.StatusForbidden {
		t.Errorf("%d %s", got.status, got.body)
	}
	if n := e.db.Connection.Query().CountX(t.Context()); n != 0 {
		t.Errorf("%d connections", n)
	}
}

func TestLimitOfCodes(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	for range maxRequests {
		e.want("create", e.call("POST", "/link-requests", ""), fiber.StatusOK, "")
	}
	e.want("one too many", e.call("POST", "/link-requests", ""), fiber.StatusTooManyRequests, "rate_limited")
}

// The endpoints from before connections, for a page that is still open.
func TestOldEndpointsKnowConnections(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	ctx := t.Context()
	e.db.User.Create().SetID("other").SetName("other").SetEmail("other@example.com").ExecX(ctx)
	policy := connections.PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn}, time.Now())
	connect := func(user, number, source string) {
		t.Helper()
		subject := connections.Subject{Identity: connections.Identity{Platform: "qq", PlatformUserID: number}, Source: source}
		if _, err := connections.Connect(ctx, e.db, policy, user, subject, connections.Everything(true, "")); err != nil {
			t.Fatal(err)
		}
	}
	connect("other", "123456789", connections.SourceQQMail)
	if err := verifyOwnedQQBinding(ctx, e.db, owner, "123456789"); err != errQQOwnedByAnotherUser {
		t.Errorf("a number that another user has verified as a connection: %v", err)
	}
	connect(owner, "55555", connections.SourceQQMail)
	connect(owner, "66666", connections.SourceQQInput)
	for i, want := range []int{1, 0} {
		links, _, err := clearSocialPlatform(ctx, e.helper, owner)
		if err != nil || links != want {
			t.Errorf("unlink %d: %d %v", i, links, err)
		}
	}
	if items := e.items(); len(items) != 1 || items[0].(map[string]any)["platformUserId"] != "66666" {
		t.Errorf("unlinking the own QQ left %v", items)
	}
	e.helper.RuntimeConfig = runtimeconfig.New(runtimeconfig.Snapshot{}, nil)
	if links, _, err := clearSocialPlatform(ctx, e.helper, owner); err != nil || links != 1 {
		t.Errorf("switched off, unlinking ends everything: %d %v", links, err)
	}
}

// audits returns the reasons in the system log for action, the latest first.
func (e *env) audits(action string) []string {
	var reasons []string
	for _, entry := range e.db.SystemLog.Query().Where(systemlog.ActionEQ(action)).Order(postgresql.Desc(systemlog.FieldID)).AllX(e.t.Context()) {
		reasons = append(reasons, fmt.Sprint(entry.Result, " ", entry.Metadata["reason"]))
	}
	return reasons
}

func (e *env) mailCode(number, code string) {
	e.t.Helper()
	key := e.redis.KeyBuilder().BuildOwnedEmailVerifyKey(owner, number+"@qq.com")
	if err := e.redis.Redis.Set(e.t.Context(), key, "generation:"+code, time.Minute).Err(); err != nil {
		e.t.Fatal(err)
	}
}

const wholeQQ = `{"qq":"123456789","accountScope":"all","dataTypes":["suite"]}`

// Unlinking and verifying from before connections, during an outage of the
// settings.
func TestOldEndpointsDuringAnOutageOfTheSettings(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOff)
	for name, settings := range runtimeconfigtest.DuringOutage(t, runtimeconfig.Snapshot{}) {
		e.helper.RuntimeConfig = settings
		e.db.SocialPlatformInfo.Create().SetUserID(owner).SetPlatform("qq").SetPlatformUserID("55555").SetVerified(true).ExecX(t.Context())
		e.db.AuthorizeSocialPlatformInfo.Create().SetUserID(owner).SetPlatform("qq").SetPlatformUserID("66666").SetPlatformID(1).ExecX(t.Context())
		if links, grants, err := clearSocialPlatform(t.Context(), e.helper, owner); err != nil || links != 1 || grants != 1 {
			t.Errorf("%s: %d links, %d grants, %v", name, links, grants, err)
		}
	}
}

// A link beside a connection would open everything whenever connections are not
// in use, whatever the user has chosen.
func TestOldMailVerificationMakesAConnection(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	e.app.Post("/old", func(c fiber.Ctx) error { c.Locals("userID", owner); return c.Next() }, handleVerifyQQMail(e.helper))
	verify := func(number string) (int, string) {
		t.Helper()
		e.mailCode(number, "654321")
		req := httptest.NewRequest("POST", "/old", strings.NewReader(`{"qq":"`+number+`","oneTimePassword":"654321"}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := e.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode, string(body)
	}
	e.want("type it", e.call("POST", "/qq", wholeQQ), fiber.StatusOK, "")
	for _, number := range []string{"123456789", "55555"} {
		if status, body := verify(number); status != fiber.StatusOK || !strings.Contains(body, `"socialPlatformInfo":{"platform":"qq","userId":"`+number+`","verified":true}`) {
			t.Errorf("%s: %d %s", number, status, body)
		}
	}
	if n := e.db.SocialPlatformInfo.Query().CountX(t.Context()); n != 0 {
		t.Errorf("%d links beside the connections", n)
	}
	var types []string
	for _, item := range e.items() {
		i := item.(map[string]any)
		types = append(types, fmt.Sprintf("%v %v %v %v", i["platformUserId"], i["source"], i["dataTypes"], i["allowListAccounts"]))
	}
	if got := strings.Join(types, "; "); got != "55555 qq_mail [suite mysekai] true; 123456789 qq_mail [suite] true" {
		t.Error(got)
	}
	e.db.User.Create().SetID("other").SetName("other").SetEmail("other@example.com").ExecX(t.Context())
	e.db.Connection.Delete().Where(connection.PlatformUserIDEQ("55555")).ExecX(t.Context())
	subject := connections.Subject{Identity: connections.Identity{Platform: "qq", PlatformUserID: "55555"}, Source: connections.SourceQQMail}
	policy := connections.PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn}, time.Now())
	if _, err := connections.Connect(t.Context(), e.db, policy, "other", subject, connections.Everything(true, "")); err != nil {
		t.Fatal(err)
	}
	if status, body := verify("55555"); status != fiber.StatusConflict || !strings.Contains(body, errQQOwnedByAnotherUser.Error()) {
		t.Errorf("the number of another user: %d %s", status, body)
	}
	if status, body := verify("1234"); status != fiber.StatusBadRequest {
		t.Errorf("no QQ number: %d %s", status, body)
	}
	// The profile shows the older link, so the answer must not name another one.
	e.db.SocialPlatformInfo.Create().SetUserID(owner).SetPlatform("qq").SetPlatformUserID("100000").SetVerified(true).ExecX(t.Context())
	if status, body := verify("200000"); status != fiber.StatusBadRequest || !strings.Contains(body, errQQReplacement.Error()) {
		t.Errorf("a second number beside the older link: %d %s", status, body)
	}
}

func TestOldBotVerificationKnowsVerifiedConnections(t *testing.T) {
	for mode, want := range map[string]struct {
		status int
		text   string
	}{
		runtimeconfig.ConnectionsOff: {fiber.StatusConflict, "this social platform account is already bound"},
		runtimeconfig.ConnectionsOn:  {fiber.StatusBadRequest, "verification key expired or not found"},
	} {
		t.Run(mode, func(t *testing.T) { checkOldBotVerification(t, mode, want.status, want.text) })
	}
}

func checkOldBotVerification(t *testing.T, mode string, wantStatus int, wantText string) {
	t.Helper()
	e := newEnv(t, mode)
	ctx := t.Context()
	e.db.User.Create().SetID("other").SetName("other").SetEmail("other@example.com").ExecX(ctx)
	subject := connections.Subject{Identity: connections.Identity{Platform: "qq", PlatformUserID: "55555"}, Source: connections.SourceQQMail}
	policy := connections.PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn}, time.Now())
	if _, err := connections.Connect(ctx, e.db, policy, "other", subject, connections.Everything(true, "")); err != nil {
		t.Fatal(err)
	}
	keys := e.redis.KeyBuilder()
	if err := addSocialChallengeOwner(ctx, e.redis, "qq", "55555", owner, time.Now()); err != nil {
		t.Fatal(err)
	}
	challenge, err := encodeSocialVerificationChallenge(keys, "fixture-code", owner, "fixture-status")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.redis.SetCache(ctx, keys.BuildSocialVerificationChallengeKey("qq", "55555", owner), challenge, time.Minute); err != nil {
		t.Fatal(err)
	}
	e.app.Post("/bot", handleVerifySocialPlatform(e.helper, NewBotVerifyConfig(BotVerifyConfigOptions{Token: "fixture-bot-secret"})))
	req := httptest.NewRequest("POST", "/bot", strings.NewReader(`{"platform":"qq","userId":"55555","oneTimePassword":"fixture-code"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer fixture-bot-secret")
	resp, err := e.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != wantStatus || !strings.Contains(string(body), wantText) {
		t.Errorf("%d %s", resp.StatusCode, body)
	}
	if n := e.db.SocialPlatformInfo.Query().CountX(ctx); n != 0 {
		t.Error("the older link was made")
	}
}

func TestClearingRemovesALinkThatWasNeverVerified(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	e.db.SocialPlatformInfo.Create().SetUserID(owner).SetPlatform("qq").SetPlatformUserID("55555").ExecX(t.Context())
	e.want("another connection", e.call("POST", "/qq", wholeQQ), fiber.StatusOK, "")
	for i, want := range []int{1, 0} {
		if links, _, err := clearSocialPlatform(t.Context(), e.helper, owner); err != nil || links != want {
			t.Errorf("clearing %d: %d %v", i, links, err)
		}
	}
	if items := e.items(); len(items) != 1 || e.db.SocialPlatformInfo.Query().CountX(t.Context()) != 0 {
		t.Errorf("left: %v", items)
	}
}

// What is stored is answered, logged and mailed as such, whatever fails after it.
func TestStoredChangesSurviveALaterFailure(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	e.helper.SMTPClient = &smtp.HarukiSMTPClient{Addr: "127.0.0.1:1", From: "noreply@example.com", Timeout: time.Second}
	e.session = "owner@unconfirmed.invalid"
	reads, failAfter := 0, 0
	e.db.Connection.Use(func(next postgresql.Mutator) postgresql.Mutator {
		return postgresql.MutateFunc(func(ctx context.Context, m postgresql.Mutation) (postgresql.Value, error) {
			reads, failAfter = 0, 1 // the one in the transaction
			return next.Mutate(ctx, m)
		})
	})
	e.db.Connection.Intercept(postgresql.InterceptFunc(func(next postgresql.Querier) postgresql.Querier {
		return postgresql.QuerierFunc(func(ctx context.Context, query postgresql.Query) (postgresql.Value, error) {
			if reads++; failAfter > 0 && reads > failAfter {
				return nil, errors.New("fixture outage")
			}
			return next.Query(ctx, query)
		})
	}))
	added := e.want("connect", e.call("POST", "/qq", wholeQQ), fiber.StatusOK, "")
	if added.data["platformUserId"] != "123456789" || added.data["status"] != "active" {
		t.Errorf("answer: %s", added.body)
	}
	if got := e.audits("user.connection.connect"); len(got) != 1 || got[0] != "success ok" {
		t.Errorf("system log: %v", got)
	}
	if n, err := e.redis.Redis.Get(t.Context(), e.redis.KeyBuilder().BuildConnectionRateLimitKey("mail", owner)).Int(); err != nil || n != 1 {
		t.Errorf("%d mails, %v", n, err)
	}

	failAfter = 0
	e.db.SocialPlatformInfo.Intercept(postgresql.InterceptFunc(func(next postgresql.Querier) postgresql.Querier {
		return postgresql.QuerierFunc(func(ctx context.Context, query postgresql.Query) (postgresql.Value, error) {
			if at := ent.QueryFromContext(ctx); at != nil && at.Op == ent.OpQueryExist { // that of QQFeatures
				return nil, errors.New("fixture outage")
			}
			return next.Query(ctx, query)
		})
	}))
	ended := e.want("end", e.call("DELETE", "/"+added.data["id"].(string), ""), fiber.StatusOK, "")
	if features, ok := ended.data["qqFeaturesEnabled"]; !ok || features != nil {
		t.Errorf("answer: %s", ended.body)
	}
	if got := e.audits("user.connection.revoke"); len(got) != 1 || got[0] != "success ok" {
		t.Errorf("system log: %v", got)
	}
}

func TestRefusedMailCodesHaveAReason(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	verify := func() answer {
		return e.call("POST", "/qq/verify", `{"qq":"123456789","oneTimePassword":"000000"}`)
	}
	if got := e.want("no code", verify(), fiber.StatusBadRequest, "mail_code_invalid"); !strings.Contains(got.body, "verification code expired or not found") {
		t.Errorf("no code: %s", got.body)
	}
	e.mailCode("123456789", "654321")
	var got answer
	for i := 0; i < 100 && got.status != fiber.StatusTooManyRequests; i++ {
		e.mailCode("123456789", "654321")
		got = verify()
	}
	e.want("too many", got, fiber.StatusTooManyRequests, "rate_limited")
	reasons := e.audits("user.connection.verify_qq")
	if len(reasons) < 3 || reasons[0] != "failure rate_limited" || reasons[1] != "failure mail_code_invalid" || reasons[len(reasons)-1] != "failure mail_code_invalid" {
		t.Errorf("system log: %v", reasons)
	}
}

func TestClaimedRequestAlwaysSaysWhereItCameFrom(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	code, _ := e.call("POST", "/link-requests", "").data["code"].(string)
	if got := e.call("GET", "/link-requests/current", ""); strings.Contains(got.body, "inGroup") {
		t.Errorf("issued: %s", got.body)
	}
	normalized, _ := connections.NormalizeCode(code)
	subject := connections.Subject{Identity: connections.Identity{Platform: connections.PlatformQQBot, PlatformUserID: botUser}, BotID: "7", IdentityGroup: "g"}
	if _, _, err := e.requests.Claim(t.Context(), normalized, subject, false); err != nil {
		t.Fatal(err)
	}
	if got := e.call("GET", "/link-requests/current", ""); got.data["inGroup"] != false || got.data["displayName"] != "" {
		t.Errorf("claimed: %s", got.body)
	}
}

// Another request can give the grant with this ID to somebody else before the
// lock is held, which is for the identity from before.
func TestChangeIsForTheIdentityThatIsLocked(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	grant := e.db.AuthorizeSocialPlatformInfo.Create().SetUserID(owner).SetPlatform("qq").SetPlatformUserID("55555").SetPlatformID(1).SaveX(t.Context())
	reads := 0
	e.db.AuthorizeSocialPlatformInfo.Intercept(postgresql.InterceptFunc(func(next postgresql.Querier) postgresql.Querier {
		return postgresql.QuerierFunc(func(ctx context.Context, query postgresql.Query) (postgresql.Value, error) {
			if reads++; reads == 2 {
				e.db.AuthorizeSocialPlatformInfo.UpdateOne(grant).SetPlatformUserID("66666").ExecX(ctx)
			}
			return next.Query(ctx, query)
		})
	}))
	e.want("change", e.call("PATCH", fmt.Sprintf("/g%d", grant.ID), `{"note":"x"}`), fiber.StatusNotFound, "connection_not_found")
	if n := e.db.Connection.Query().CountX(t.Context()); n != 0 {
		t.Errorf("%d connections", n)
	}
}

// ★ A QQ user agrees to pictures made in Japan on their own, for each connection,
// and can take it back. Nothing else depends on it.
func TestAbroadRenderIsAChoiceOfItsOwn(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	stored := func() *time.Time { return e.db.Connection.Query().OnlyX(t.Context()).AbroadConsentAt }
	const whole = `"accountScope":"all","dataTypes":["suite"]`

	got := e.want("connect", e.call("POST", "/qq", `{"qq":"55555",`+whole+`}`), fiber.StatusOK, "")
	if got.data["abroadRender"] != false || stored() != nil {
		t.Errorf("nobody has agreed: %s", got.body)
	}
	id, _ := got.data["id"].(string)
	patch := func(body string) answer { return e.want(body, e.call("PATCH", "/"+id, body), fiber.StatusOK, "") }
	if got := patch(`{"abroadRender":true}`); got.data["abroadRender"] != true || got.data["accountScope"] != "all" || got.data["id"] != id {
		t.Errorf("agreed: %s", got.body)
	}
	at := stored()
	if at == nil || time.Since(*at) > time.Minute {
		t.Fatalf("agreed at %v", at)
	}
	// What does not name it leaves it alone, the time as well.
	patch(`{"note":"mine"}`)
	patch(`{"abroadRender":true}`)
	e.want("connect again", e.call("POST", "/qq", `{"qq":"55555",`+whole+`}`), fiber.StatusOK, "")
	if again := stored(); again == nil || !again.Equal(*at) {
		t.Errorf("agreed at %v, now at %v", at, again)
	}
	if got := patch(`{"abroadRender":false}`); got.data["abroadRender"] != false || got.data["status"] != "active" || stored() != nil {
		t.Errorf("taken back: %s", got.body)
	}
	var logged []any
	for _, row := range e.db.SystemLog.Query().Where(systemlog.ActionEQ("user.connection.update"), systemlog.ResultEQ("success")).Order(systemlog.ByID()).AllX(t.Context()) {
		logged = append(logged, row.Metadata["abroadRender"])
	}
	if want := []any{true, true, true, false}; !reflect.DeepEqual(logged, want) {
		t.Errorf("logged %v, want %v", logged, want)
	}

	// An ended connection takes the consent with it.
	patch(`{"abroadRender":true}`)
	e.want("end", e.call("DELETE", "/"+id, ""), fiber.StatusOK, "")
	if got := e.want("connect anew", e.call("POST", "/qq", `{"qq":"55555",`+whole+`}`), fiber.StatusOK, ""); got.data["abroadRender"] != false {
		t.Errorf("a new connection: %s", got.body)
	}
}

func TestAbroadRenderOfAUserOfTheOfficialBot(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	connect := func(more string) answer {
		t.Helper()
		code, _ := e.call("POST", "/link-requests", "").data["code"].(string)
		number := e.claim(code)
		return e.want("confirm", e.call("POST", "/link-requests/current/confirm", `{"confirmNumber":"`+number+`","accountScope":"all","dataTypes":["suite"]`+more+`}`), fiber.StatusOK, "")
	}
	// The consent that Discord and Telegram need says something else.
	if got := connect(`,"abroadConsent":true`); got.data["abroadRender"] != false {
		t.Errorf("not this consent: %s", got.body)
	}
	if got := connect(`,"abroadRender":true`); got.data["abroadRender"] != true {
		t.Errorf("agreed while connecting: %s", got.body)
	}
	code, _ := e.call("POST", "/link-requests", "").data["code"].(string)
	e.claim(code)
	if previous, _ := e.call("GET", "/link-requests/current", "").data["previous"].(map[string]any); previous["abroadRender"] != true {
		t.Errorf("the page has to know the choice from before: %v", previous)
	}
	if got := connect(""); got.data["abroadRender"] != true {
		t.Errorf("connected again without a word about it: %s", got.body)
	}
}

// A row from before connections never says that somebody has agreed. Saying it on
// the page makes a connection of the row.
func TestAbroadRenderOfAGrantFromBefore(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	e.db.AuthorizeSocialPlatformInfo.Create().SetUserID(owner).SetPlatform("qq").SetPlatformUserID("55555").SetPlatformID(1).SetAllowFastVerification(true).ExecX(t.Context())
	before, _ := e.items()[0].(map[string]any)
	if before["abroadRender"] != false || before["status"] != "active" {
		t.Fatalf("before: %v", before)
	}
	got := e.want("agree", e.call("PATCH", "/"+before["id"].(string), `{"abroadRender":true}`), fiber.StatusOK, "")
	if got.data["abroadRender"] != true || got.data["accountScope"] != "all" || got.data["allowListAccounts"] != true || e.db.AuthorizeSocialPlatformInfo.Query().CountX(t.Context()) != 0 {
		t.Errorf("after: %s", got.body)
	}
}

// With Discord and Telegram there is no connection without the consent, so to
// take it back means to end the connection.
func TestTheConsentOfDiscordIsNoSwitch(t *testing.T) {
	e := newEnv(t, runtimeconfig.ConnectionsOn)
	policy, err := connections.LoadPolicy(t.Context(), e.helper)
	if err != nil {
		t.Fatal(err)
	}
	subject := connections.Subject{Identity: connections.Identity{Platform: connections.PlatformDiscord, PlatformUserID: "55555"}, BotID: "8", Source: connections.SourceLinkCode, AbroadConsentAt: time.Now()}
	if _, err := connections.Connect(t.Context(), e.db, policy, owner, subject, connections.Everything(true, "")); err != nil {
		t.Fatal(err)
	}
	item, _ := e.items()[0].(map[string]any)
	id, _ := item["id"].(string)
	if item["abroadRender"] != true {
		t.Errorf("item: %v", item)
	}
	e.want("switch off", e.call("PATCH", "/"+id, `{"abroadRender":false}`), fiber.StatusBadRequest, "invalid_request")
	e.want("something else", e.call("PATCH", "/"+id, `{"note":"mine"}`), fiber.StatusOK, "")
	if e.db.Connection.Query().OnlyX(t.Context()).AbroadConsentAt == nil {
		t.Error("the consent is gone")
	}
}
