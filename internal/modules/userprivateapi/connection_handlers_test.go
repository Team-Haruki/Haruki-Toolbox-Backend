package userprivateapi

import (
	json "encoding/json/v2"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api/data"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/connections"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/gofiber/fiber/v3"
)

const (
	testToken   = "a-token-of-the-tests"
	testBotUser = "abababababababababababababababababababababababababababababababab_102000001"
)

// useRoutes replaces the app by one with all private routes and these settings.
func (e *privateTestEnv) useRoutes(settings runtimeconfig.Connections) {
	e.app = fiber.New()
	e.helper.Router = e.app
	e.helper.RuntimeConfig = runtimeconfig.New(runtimeconfig.Snapshot{PrivateAPIToken: testToken, Connections: settings}, nil)
	RegisterUserPrivateAPIRoutes(e.helper)
}

type answer struct {
	status int
	header http.Header
	body   string
	data   map[string]any
}

func (a answer) code() string { code, _ := a.data["code"].(string); return code }

func (e *privateTestEnv) call(t *testing.T, method, path string, body any) answer {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = strings.NewReader(string(raw))
	}
	req := httptest.NewRequest(method, path, reader)
	req.Header.Set("Authorization", testToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var envelope struct {
		UpdatedData map[string]any `json:"updatedData"`
	}
	_ = json.Unmarshal(raw, &envelope)
	return answer{resp.StatusCode, resp.Header, string(raw), envelope.UpdatedData}
}

func botIdentity(more map[string]any) map[string]any {
	body := map[string]any{"platform": "qqbot", "platform_user_id": testBotUser, "bot_id": "7", "display_name": "Bot", "identity_group": "qqbot:102000001"}
	for k, v := range more {
		body[k] = v
	}
	return body
}

func TestReadSaysWhyItIsRefused(t *testing.T) {
	env := newPrivateTestEnv(t, nil)
	ctx := t.Context()
	db := env.helper.DBManager.DB
	env.seed(t, cloudProfile, ownedGameUserID, testStamp, `{"a":1}`)
	path := func(account int64, platform, user string) string {
		return "/api/private/game-data/jp/suite/" + strconv.FormatInt(account, 10) + "?profile=cloud&platform=" + platform + "&platform_user_id=" + user
	}
	refused := func(what string, got answer, code string) {
		t.Helper()
		if got.status != fiber.StatusForbidden || got.code() != code || !strings.Contains(got.body, `"message":"forbidden: `) {
			t.Errorf("%s: %d %s, want 403 with the code %q", what, got.status, got.body, code)
		}
	}

	env.useRoutes(runtimeconfig.Connections{})
	refused("off", env.call(t, "GET", path(ownedGameUserID, "qqbot", testBotUser), nil), "")
	refused("off, banned", env.call(t, "GET", path(bannedGameUserID, "qqbot", testBotUser), nil), "")

	end := time.Now().Add(time.Hour).Truncate(time.Second)
	env.useRoutes(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn, LegacyGrantsEndAt: &end})
	refused("nothing", env.call(t, "GET", path(ownedGameUserID, "qqbot", testBotUser), nil), "connection_required")
	refused("banned", env.call(t, "GET", path(bannedGameUserID, "qqbot", testBotUser), nil), "owner_banned")

	db.AuthorizeSocialPlatformInfo.Create().SetUserID("owner").SetPlatform("qqbot").SetPlatformUserID(testBotUser).SetPlatformID(2).ExecX(ctx)
	got := env.call(t, "GET", path(ownedGameUserID, "qqbot", testBotUser), nil)
	if got.status != fiber.StatusOK || got.header.Get("X-Haruki-Grant") != "legacy" || got.header.Get("X-Haruki-Grant-Until") != end.UTC().Format(time.RFC3339) {
		t.Errorf("a grant from before: %d %v", got.status, got.header)
	}
	known := path(ownedGameUserID, "qqbot", testBotUser) + "&known_upload_time=" + strconv.FormatInt(testStamp, 10)
	if got := env.call(t, "GET", known, nil); got.status != fiber.StatusNotModified || got.header.Get("X-Haruki-Grant") != "legacy" {
		t.Errorf("the same without a body: %d %v", got.status, got.header)
	}
	if got := env.call(t, "GET", path(ownedGameUserID, "qq", "100"), nil); got.status != fiber.StatusOK || got.header.Get("X-Haruki-Grant") != "" {
		t.Errorf("the own QQ: %d %v", got.status, got.header)
	}
	past := time.Now().Add(-time.Minute)
	env.useRoutes(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn, LegacyGrantsEndAt: &past})
	refused("after the date", env.call(t, "GET", path(ownedGameUserID, "qqbot", testBotUser), nil), "grant_needs_confirm")
	if got := env.call(t, "POST", "/api/private/connections/confirm-legacy", botIdentity(nil)); got.status != fiber.StatusOK || got.data["confirmed"] != 1.0 || got.data["total"] != 1.0 {
		t.Errorf("confirm: %d %s", got.status, got.body)
	}
	if got := env.call(t, "GET", path(ownedGameUserID, "qqbot", testBotUser), nil); got.status != fiber.StatusOK || got.header.Get("X-Haruki-Grant") != "" {
		t.Errorf("confirmed: %d %s", got.status, got.body)
	}
}

func TestClaimLinkCode(t *testing.T) {
	env := newPrivateTestEnv(t, nil)
	env.useRoutes(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn})
	requests, err := connections.NewRequests(env.helper.DBManager.Redis)
	if err != nil {
		t.Fatal(err)
	}
	code, _, err := requests.Issue(t.Context(), "owner", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	claim := func(more map[string]any) answer {
		t.Helper()
		return env.call(t, "POST", "/api/private/connection-links/claim", botIdentity(more))
	}
	for name, tc := range map[string]struct {
		more map[string]any
		code string
	}{
		"a QQ number": {map[string]any{"platform": "qq", "code": code}, "platform_not_supported"},
		"no group":    {map[string]any{"identity_group": "", "code": code}, "invalid_request"},
		"long name":   {map[string]any{"display_name": strings.Repeat("x", 129), "code": code}, "invalid_request"},
	} {
		if got := claim(tc.more); got.status != fiber.StatusBadRequest || got.code() != tc.code {
			t.Errorf("%s: %d %s", name, got.status, got.body)
		}
	}
	first := claim(map[string]any{"code": strings.ToLower(code), "in_group": true})
	number, _ := first.data["confirm_number"].(string)
	if first.status != fiber.StatusOK || len(number) != 4 || first.data["expires_in"].(float64) < 590 {
		t.Fatalf("claim: %d %s", first.status, first.body)
	}
	// Repeating it is not counted, however often the bot does so.
	for range 2 * maxClaimsPerIdentity {
		if got := claim(map[string]any{"code": code}); got.status != fiber.StatusOK || got.data["confirm_number"] != number {
			t.Fatalf("repeated: %d %s", got.status, got.body)
		}
	}
	if got := claim(map[string]any{"code": code, "platform_user_id": "another"}); got.status != fiber.StatusConflict || got.code() != "link_code_used" {
		t.Errorf("another identity: %d %s", got.status, got.body)
	}
	for i, wrong := range []string{"BCDF-GHJK", "nonsense", "", "BCDF-GHJL", "x"} {
		got := claim(map[string]any{"code": wrong})
		if i < maxClaimsPerIdentity-1 {
			if got.status != fiber.StatusNotFound || got.code() != "link_code_invalid" {
				t.Errorf("%q: %d %s", wrong, got.status, got.body)
			}
		} else if wait, err := strconv.Atoi(got.header.Get("Retry-After")); got.status != fiber.StatusTooManyRequests || got.code() != "rate_limited" || err != nil || wait <= 0 || wait > 600 {
			t.Errorf("%q: %d %s %v", wrong, got.status, got.body, got.header)
		}
	}
	// That user could go on for hours; the bot has to answer others.
	for range 50 {
		claim(map[string]any{"code": "x"})
	}
	key := env.helper.DBManager.Redis.KeyBuilder().BuildConnectionRateLimitKey("claim-bot", "7")
	if n, err := env.helper.DBManager.Redis.Redis.Get(t.Context(), key).Int(); err != nil || n > maxClaimsPerIdentity+1 {
		t.Errorf("%d codes count for the bot (%v)", n, err)
	}
	env.redis.Close()
	if got := claim(map[string]any{"code": code}); got.status != fiber.StatusServiceUnavailable {
		t.Errorf("without Redis: %d %s", got.status, got.body)
	}
}

func TestUsersOfDiscordAndTelegramConnect(t *testing.T) {
	for _, platform := range []string{"discord", "telegram"} {
		t.Run(platform, func(t *testing.T) {
			env := newPrivateTestEnv(t, nil)
			env.useRoutes(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn})
			db := env.helper.DBManager.DB
			requests, err := connections.NewRequests(env.helper.DBManager.Redis)
			if err != nil {
				t.Fatal(err)
			}
			code, _, err := requests.Issue(t.Context(), "owner", time.Now())
			if err != nil {
				t.Fatal(err)
			}
			const userID = "80351110224678912"
			who := func(more map[string]any) map[string]any {
				body := botIdentity(map[string]any{"platform": platform, "platform_user_id": userID, "identity_group": platform + ":1", "code": code})
				maps.Copy(body, more)
				return body
			}
			for name, tc := range map[string]struct {
				more map[string]any
				code string
			}{
				"no number":    {map[string]any{"platform_user_id": "someone"}, "invalid_request"},
				"a group":      {map[string]any{"platform_user_id": "-1001234"}, "invalid_request"},
				"capital":      {map[string]any{"platform": strings.ToUpper(platform[:1]) + platform[1:]}, "platform_not_supported"},
				"with a blank": {map[string]any{"platform": " " + platform}, "platform_not_supported"},
			} {
				if got := env.call(t, "POST", "/api/private/connection-links/claim", who(tc.more)); got.status != fiber.StatusBadRequest || got.code() != tc.code {
					t.Errorf("%s: %d %s", name, got.status, got.body)
				}
			}
			if got := env.call(t, "POST", "/api/private/connections/confirm-legacy", who(nil)); got.status != fiber.StatusBadRequest || got.code() != "platform_not_supported" {
				t.Errorf("confirming earlier grants: %d %s", got.status, got.body)
			}
			if got := env.call(t, "POST", "/api/private/connection-links/claim", who(nil)); got.status != fiber.StatusOK {
				t.Fatalf("claim: %d %s", got.status, got.body)
			}
			claimed, err := requests.Current(t.Context(), "owner", time.Now())
			if err != nil || claimed.Subject.Platform != platform || claimed.Subject.IdentityGroup != platform+":1" {
				t.Fatalf("claimed: %+v %v", claimed, err)
			}
			claimed.Subject.AbroadConsentAt = time.Now()
			if _, err := connections.Connect(t.Context(), db, connections.PolicyAt(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn}, time.Now()),
				"owner", claimed.Subject, connections.Everything(true, "")); err != nil {
				t.Fatal(err)
			}
			list := func(id string) answer {
				return env.call(t, "GET", "/api/private/connections?platform="+platform+"&platform_user_id="+id, nil)
			}
			if got := list("x"); got.status != fiber.StatusBadRequest || got.code() != "invalid_request" {
				t.Errorf("list without a number: %d %s", got.status, got.body)
			}
			items, _ := list(userID).data["items"].([]any)
			if len(items) != 1 {
				t.Fatalf("list: %v", items)
			}
			end := map[string]any{"platform": platform, "platform_user_id": userID, "id": items[0].(map[string]any)["id"]}
			if got := env.call(t, "POST", "/api/private/connections/disconnect", end); got.status != fiber.StatusOK || got.data["disconnected"] != 1.0 {
				t.Errorf("end: %d %s", got.status, got.body)
			}
			end["platform_user_id"] = "x"
			if got := env.call(t, "POST", "/api/private/connections/disconnect", end); got.status != fiber.StatusBadRequest || got.code() != "invalid_request" {
				t.Errorf("end without a number: %d %s", got.status, got.body)
			}
		})
	}
}

func TestIdentityListsAndEndsItsConnections(t *testing.T) {
	env := newPrivateTestEnv(t, nil)
	env.useRoutes(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn})
	db := env.helper.DBManager.DB
	choice := connections.Choice{AccountScope: connections.ScopeSelected, DataTypes: []string{connections.DataSuite}, AllowListAccounts: true,
		Accounts: []postgresql.GameAccountKey{{Server: "jp", GameUserID: "1001"}}}
	subject := connections.Subject{Identity: connections.Identity{Platform: "qqbot", PlatformUserID: testBotUser}, BotID: "7", Source: connections.SourceLinkCode}
	if _, err := connections.Connect(t.Context(), db, connections.PolicyAt(runtimeconfig.Connections{}, time.Now()), "owner", subject, choice); err != nil {
		t.Fatal(err)
	}
	list := "/api/private/connections?platform=qqbot&platform_user_id=" + testBotUser
	got := env.call(t, "GET", list, nil)
	items, _ := got.data["items"].([]any)
	if got.status != fiber.StatusOK || len(items) != 1 || strings.Contains(got.body, "owner\"") {
		t.Fatalf("list: %d %s", got.status, got.body)
	}
	item := items[0].(map[string]any)
	if item["owner_name"] != "o***" || item["account_count"] != 1.0 || item["source"] != "link_code" || item["needs_confirm"] != false {
		t.Errorf("item: %v", item)
	}
	end := func(platform, user string) answer {
		return env.call(t, "POST", "/api/private/connections/disconnect", map[string]any{"platform": platform, "platform_user_id": user, "id": item["id"]})
	}
	if got := end("qqbot", "another"); got.status != fiber.StatusOK || got.data["disconnected"] != 0.0 {
		t.Errorf("another identity: %d %s", got.status, got.body)
	}
	if got := end("qq", "100"); got.status != fiber.StatusBadRequest || got.code() != "platform_not_supported" {
		t.Errorf("a QQ number: %d %s", got.status, got.body)
	}
	// The page has changed something since the list, or the ID is of another user.
	outdated := env.call(t, "POST", "/api/private/connections/disconnect", map[string]any{"platform": "qqbot", "platform_user_id": testBotUser, "id": "g12345"})
	if outdated.status != fiber.StatusNotFound || outdated.code() != "connection_not_found" {
		t.Errorf("an ID from before, still connected: %d %s", outdated.status, outdated.body)
	}
	// Repeating what has worked is no error, whoever else is connected.
	gone := env.call(t, "POST", "/api/private/connections/disconnect", map[string]any{"platform": "qqbot", "platform_user_id": testBotUser, "id": "c12345"})
	if gone.status != fiber.StatusOK || gone.data["disconnected"] != 0.0 {
		t.Errorf("a connection that has ended: %d %s", gone.status, gone.body)
	}
	for _, want := range []float64{1, 0} {
		if got := end("qqbot", testBotUser); got.status != fiber.StatusOK || got.data["disconnected"] != want {
			t.Errorf("end: %d %s, want %v", got.status, got.body, want)
		}
	}
	if got := env.call(t, "GET", list, nil); !strings.Contains(got.body, `"items":[]`) {
		t.Errorf("after that: %s", got.body)
	}
}

func TestNewPrivateRoutesNeedTheToken(t *testing.T) {
	env := newPrivateTestEnv(t, nil)
	env.useRoutes(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn})
	for _, route := range []string{"POST /connection-links/claim", "POST /connections/confirm-legacy", "GET /connections", "POST /connections/disconnect"} {
		method, path, _ := strings.Cut(route, " ")
		resp, err := env.app.Test(httptest.NewRequest(method, "/api/private"+path, nil))
		if err != nil || resp.StatusCode != fiber.StatusUnauthorized {
			t.Errorf("%s: %v %v", route, resp, err)
		}
	}
}

// ★ Cloud lets a picture with this data be made in Japan only if the answer says
// so, and the answer says so only for the connection that opened the account.
func TestReadSaysIfPicturesMayBeMadeAbroad(t *testing.T) {
	env := newPrivateTestEnv(t, nil)
	ctx, db := t.Context(), env.helper.DBManager.DB
	env.seed(t, cloudProfile, ownedGameUserID, testStamp, `{"a":1}`)
	// Cloud reads single fields as well, and the time of the upload alone.
	stored, err := data.CompressGameDataBodyZstd([]byte("{}"))
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"a", "upload_time"} {
		key := harukiRedis.BuildVersionedGameDataCacheKey(privateCacheSurfaceKeyed, "jp", "suite", ownedGameUserID, field, testStamp, env.helper.DBManager.GameData.HarvestSchemaFingerprint("jp"))
		if err := env.helper.DBManager.Redis.SetGameDataBodyCache(ctx, "jp", "suite", ownedGameUserID, key, string(stored), time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	env.useRoutes(runtimeconfig.Connections{Mode: runtimeconfig.ConnectionsOn})
	path := "/api/private/game-data/jp/suite/" + strconv.FormatInt(ownedGameUserID, 10) + "?platform=qqbot&platform_user_id=" + testBotUser
	want := func(what, header string) {
		t.Helper()
		for suffix, status := range map[string]int{
			"&profile=cloud": fiber.StatusOK, "&key=a": fiber.StatusOK, "&key=upload_time": fiber.StatusOK,
			"&profile=cloud&known_upload_time=" + strconv.FormatInt(testStamp, 10): fiber.StatusNotModified,
		} {
			if got := env.call(t, "GET", path+suffix, nil); got.status != status || got.header.Get("X-Haruki-Abroad-Render") != header {
				t.Errorf("%s%s: %d %v, want %d and %q", what, suffix, got.status, got.header, status, header)
			}
		}
	}
	db.AuthorizeSocialPlatformInfo.Create().SetUserID("owner").SetPlatform("qqbot").SetPlatformUserID(testBotUser).SetPlatformID(2).ExecX(ctx)
	want("a grant from before", "")
	env.call(t, "POST", "/api/private/connections/confirm-legacy", botIdentity(nil))
	want("the same, confirmed", "")

	policy, err := connections.LoadPolicy(ctx, env.helper)
	if err != nil {
		t.Fatal(err)
	}
	bot := connections.Identity{Platform: connections.PlatformQQBot, PlatformUserID: testBotUser}
	connect := func(user string, abroad bool) {
		t.Helper()
		choice := connections.Everything(true, "")
		choice.AbroadRender = abroad
		if _, err := connections.Connect(ctx, db, policy, user, connections.Subject{Identity: bot, BotID: "7", Source: connections.SourceLinkCode}, choice); err != nil {
			t.Fatal(err)
		}
	}
	db.User.Create().SetID("somebody").SetName("somebody").SetEmail("somebody@example.com").ExecX(ctx)
	connect("owner", false)
	connect("somebody", true)
	want("only somebody else has agreed", "")
	connect("owner", true)
	want("agreed", "allowed")
	connect("owner", false)
	want("taken back", "")
}
