package usersocial

import (
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	_ "github.com/mattn/go-sqlite3"

	"github.com/gofiber/fiber/v3"
)

func TestVerifySocialPlatformUsesRouteScopedBotVerifyConfig(t *testing.T) {
	t.Parallel()

	apiHelper := &harukiAPIHelper.HarukiToolboxRouterHelpers{}
	app := fiber.New()
	app.Post("/first", handleVerifySocialPlatform(apiHelper, NewBotVerifyConfig(BotVerifyConfigOptions{Token: "first-secret"})))
	app.Post("/second", handleVerifySocialPlatform(apiHelper, NewBotVerifyConfig(BotVerifyConfigOptions{Token: "second-secret"})))

	tests := []struct {
		name       string
		path       string
		token      string
		wantStatus int
	}{
		{name: "first route accepts first secret", path: "/first", token: "first-secret", wantStatus: fiber.StatusBadRequest},
		{name: "second route rejects first secret", path: "/second", token: "first-secret", wantStatus: fiber.StatusUnauthorized},
		{name: "second route accepts second secret", path: "/second", token: "second-secret", wantStatus: fiber.StatusBadRequest},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, test.path, strings.NewReader("{"))
			req.Header.Set("Authorization", "Bearer "+test.token)
			req.Header.Set("Content-Type", "application/json")
			response, err := app.Test(req)
			if err != nil {
				t.Fatalf("app.Test() error: %v", err)
			}
			defer func() { _ = response.Body.Close() }()
			if response.StatusCode != test.wantStatus {
				t.Fatalf("status = %d, want %d", response.StatusCode, test.wantStatus)
			}
		})
	}
}

func TestVerifySocialPlatformAtomicallyLimitsConcurrentGuesses(t *testing.T) {
	const requestCount = 32

	apiHelper := newSocialRateLimitTestHelper(t)
	redis := apiHelper.DBManager.Redis
	keys := redis.KeyBuilder()
	storageKey := keys.BuildSocialVerificationChallengeKey(string(harukiAPIHelper.SocialPlatformQQ), "target-user", "owner")
	if err := addSocialChallengeOwner(t.Context(), redis, "qq", "target-user", "owner", time.Now()); err != nil {
		t.Fatal(err)
	}
	challenge, err := encodeSocialVerificationChallenge(keys, "correct-code", "owner", "status-token")
	if err != nil {
		t.Fatal(err)
	}
	if err := redis.SetCache(t.Context(), storageKey, challenge, time.Minute); err != nil {
		t.Fatalf("SetCache() error: %v", err)
	}

	app := fiber.New()
	app.Post("/verify", handleVerifySocialPlatform(apiHelper, NewBotVerifyConfig(BotVerifyConfigOptions{Token: "bot-secret"})))

	statuses := make(chan int, requestCount)
	errs := make(chan error, requestCount)
	var wg sync.WaitGroup
	for range requestCount {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest(http.MethodPost, "/verify", strings.NewReader(`{"platform":"qq","userId":"target-user","oneTimePassword":"wrong-code"}`))
			req.Header.Set("Authorization", "Bearer bot-secret")
			req.Header.Set("Content-Type", "application/json")
			response, err := app.Test(req)
			if err != nil {
				errs <- err
				return
			}
			defer func() { _ = response.Body.Close() }()
			statuses <- response.StatusCode
		}()
	}
	wg.Wait()
	close(errs)
	close(statuses)

	for err := range errs {
		t.Fatalf("app.Test() error: %v", err)
	}
	unauthorized := 0
	tooManyAttempts := 0
	for status := range statuses {
		switch status {
		case fiber.StatusUnauthorized:
			unauthorized++
		case fiber.StatusBadRequest:
			tooManyAttempts++
		default:
			t.Fatalf("unexpected status: %d", status)
		}
	}
	if unauthorized != socialPlatformVerifyMaxAttempts {
		t.Fatalf("unauthorized guesses = %d, want %d", unauthorized, socialPlatformVerifyMaxAttempts)
	}
	if tooManyAttempts != requestCount-socialPlatformVerifyMaxAttempts {
		t.Fatalf("limited guesses = %d, want %d", tooManyAttempts, requestCount-socialPlatformVerifyMaxAttempts)
	}
}

func TestSocialChallengeConsumesOnlyTheObservedGeneration(t *testing.T) {
	redis := newSocialRateLimitTestHelper(t).DBManager.Redis
	keys := redis.KeyBuilder()
	storageKey := keys.BuildSocialVerificationChallengeKey("qq", "target-user", "owner")
	first, err := encodeSocialVerificationChallenge(keys, "code-a", "owner-a", "status-a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := encodeSocialVerificationChallenge(keys, "code-b", "owner-b", "status-b")
	if err != nil {
		t.Fatal(err)
	}
	if err := redis.SetCache(t.Context(), storageKey, second, time.Minute); err != nil {
		t.Fatal(err)
	}
	pending := socialVerificationPendingPrefix + "status-b"
	if reserved, err := redis.ReplaceCacheStringIfValueMatches(t.Context(), storageKey, first, pending); err != nil || reserved {
		t.Fatalf("old generation reserved newer record: %t, %v", reserved, err)
	}
	if reserved, err := redis.ReplaceCacheStringIfValueMatches(t.Context(), storageKey, second, pending); err != nil || !reserved {
		t.Fatalf("current challenge was not reserved: %t, %v", reserved, err)
	}
	if reserved, err := redis.ReplaceCacheStringIfValueMatches(t.Context(), storageKey, second, pending); err != nil || reserved {
		t.Fatalf("pending challenge was reused: %t, %v", reserved, err)
	}
	if err := redis.SetCache(t.Context(), storageKey, first, 2*time.Minute); err != nil {
		t.Fatal(err)
	}
	if restored, err := redis.ReplaceCacheStringIfValueMatches(t.Context(), storageKey, pending, second); err != nil || restored {
		t.Fatalf("failed generation overwrote a replacement: %t, %v", restored, err)
	}
	if consumed, err := redis.DeleteCacheIfValueMatches(t.Context(), storageKey, pending); err != nil || consumed {
		t.Fatalf("completed generation removed a replacement: %t, %v", consumed, err)
	}
}

func TestSocialVerificationIssuanceBindsChallengeAndEnforcesPerUserBudget(t *testing.T) {
	helper := newSocialRateLimitTestHelper(t)
	redis := helper.DBManager.Redis
	app := fiber.New()
	app.Post("/code/:user", func(c fiber.Ctx) error {
		c.Locals("userID", c.Params("user"))
		return c.Next()
	}, handleGenerateVerificationCode(helper))
	request := func(user, platformUser string, want int) harukiAPIHelper.GenerateSocialPlatformCodeResponse {
		t.Helper()
		raw, err := json.Marshal(harukiAPIHelper.GenerateSocialPlatformCodePayload{
			Platform: harukiAPIHelper.SocialPlatformQQ, UserID: platformUser,
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/code/"+user, strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("issuance returned %d, want %d", resp.StatusCode, want)
		}
		var result harukiAPIHelper.GenerateSocialPlatformCodeResponse
		if want == http.StatusOK {
			if err := json.UnmarshalRead(resp.Body, &result); err != nil {
				t.Fatal(err)
			}
		}
		return result
	}

	request("owner", "invalid value", http.StatusBadRequest)
	key := harukiRedis.BuildSocialPlatformVerificationIssueKey("owner")
	if err := redis.Redis.Set(t.Context(), key, 14, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	issued := request("owner", "fixture-target", http.StatusOK)
	if issued.StatusToken == "" || issued.OneTimePassword == "" {
		t.Fatal("verification response is missing required values")
	}
	var binding socialStatusTokenBinding
	if found, err := redis.GetCache(t.Context(), harukiRedis.BuildStatusTokenBindingKey(issued.StatusToken), &binding); err != nil || !found || binding.Platform != "qq" || binding.UserID != "fixture-target" {
		t.Fatalf("status token did not preserve its binding: found=%v err=%v", found, err)
	}
	request("owner", "other-target", http.StatusTooManyRequests)
	request("another-owner", "other-target", http.StatusOK)
	global := harukiRedis.BuildSocialPlatformVerificationIssueKey("")
	if err := redis.Redis.Set(t.Context(), global, 10000, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	request("fresh-owner", "fixture-target", http.StatusTooManyRequests)
	if err := redis.Redis.Set(t.Context(), global, "invalid-counter", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	request("fresh-owner", "fixture-target", http.StatusInternalServerError)
	if err := redis.Redis.Set(t.Context(), harukiRedis.BuildSocialPlatformVerificationIssueKey("broken-owner"), "invalid-counter", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	request("broken-owner", "fixture-target", http.StatusInternalServerError)
}

func TestBotVerificationBindsAndConsumesIssuedChallenge(t *testing.T) {
	helper := newSocialRateLimitTestHelper(t)
	redis := helper.DBManager.Redis
	keys := redis.KeyBuilder()
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	helper.DBManager.DB = db
	db.User.Create().SetID("owner").SetName("Owner").SetEmail("owner@example.test").ExecX(t.Context())
	app := fiber.New()
	app.Post("/verify", handleVerifySocialPlatform(helper, NewBotVerifyConfig(BotVerifyConfigOptions{Token: "fixture-bot-secret"})))
	check := func(account string, want int) {
		t.Helper()
		body := `{"platform":"qq","userId":"` + account + `","oneTimePassword":"fixture-code"}`
		req := httptest.NewRequest(http.MethodPost, "/verify", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture-bot-secret")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("verification returned %d, want %d", resp.StatusCode, want)
		}
	}
	check("invalid account", http.StatusBadRequest)
	key := keys.BuildSocialVerificationChallengeKey("qq", "fixture-account", "owner")
	if err := addSocialChallengeOwner(t.Context(), redis, "qq", "fixture-account", "owner", time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := redis.SetCache(t.Context(), key, "unreadable-legacy-state", time.Minute); err != nil {
		t.Fatal(err)
	}
	check("fixture-account", http.StatusInternalServerError)
	challenge, err := encodeSocialVerificationChallenge(keys, "fixture-code", "owner", "fixture-status")
	if err != nil {
		t.Fatal(err)
	}
	if err := redis.SetCache(t.Context(), key, challenge, time.Minute); err != nil {
		t.Fatal(err)
	}
	unavailable := enttest.Open(t, "sqlite3", "file:unavailable-social?mode=memory&cache=shared&_fk=1")
	if err := unavailable.Close(); err != nil {
		t.Fatal(err)
	}
	helper.DBManager.DB = unavailable
	check("fixture-account", http.StatusInternalServerError)
	if ttl := redis.Redis.PTTL(t.Context(), key).Val(); ttl != time.Minute {
		t.Fatalf("failed verification changed the remaining challenge TTL: %v", ttl)
	}
	helper.DBManager.DB = db
	check("fixture-account", http.StatusOK)
	check("fixture-account", http.StatusBadRequest)
	row := db.SocialPlatformInfo.Query().OnlyX(t.Context())
	if !row.Verified || row.QueryUser().OnlyIDX(t.Context()) != "owner" || row.PlatformUserID != "fixture-account" {
		t.Fatalf("unexpected verified account: %s", row.PlatformUserID)
	}
	var status string
	if found, err := redis.GetCache(t.Context(), harukiRedis.BuildStatusTokenKey("fixture-status"), &status); err != nil || !found || status != "true" {
		t.Fatalf("verification state was not advanced: found=%v err=%v", found, err)
	}
}

// Anybody may ask for a code for any platform account. That must not take the
// code away from the user who owns the account.
func TestSocialVerificationKeepsTheChallengesOfOtherUsers(t *testing.T) {
	helper := newSocialRateLimitTestHelper(t)
	redis := helper.DBManager.Redis
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	helper.DBManager.DB = db
	for _, id := range []string{"owner", "stranger"} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").ExecX(t.Context())
	}
	app := fiber.New()
	app.Post("/code/:user", func(c fiber.Ctx) error {
		c.Locals("userID", strings.Clone(c.Params("user")))
		return c.Next()
	}, handleGenerateVerificationCode(helper))
	app.Post("/verify", handleVerifySocialPlatform(helper, NewBotVerifyConfig(BotVerifyConfigOptions{Token: "fixture-bot-secret"})))
	post := func(path, body string) (int, harukiAPIHelper.GenerateSocialPlatformCodeResponse) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer fixture-bot-secret")
		resp, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var issued harukiAPIHelper.GenerateSocialPlatformCodeResponse
		if err := json.UnmarshalRead(resp.Body, &issued); err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, issued
	}
	issue := func(user string) harukiAPIHelper.GenerateSocialPlatformCodeResponse {
		t.Helper()
		status, issued := post("/code/"+user, `{"platform":"qq","userId":"12345"}`)
		if status != http.StatusOK {
			t.Fatalf("code for %s: %d", user, status)
		}
		return issued
	}
	verify := func(code string) (int, string) {
		t.Helper()
		status, answer := post("/verify", `{"platform":"qq","userId":"12345","oneTimePassword":"`+code+`"}`)
		return status, answer.Message
	}

	// The codes are random. Should two be equal, the account answers neither.
	replaced, own := issue("owner"), issue("owner")
	foreign := issue("stranger")
	for foreign.OneTimePassword == own.OneTimePassword {
		foreign = issue("stranger")
	}
	if replaced.OneTimePassword != own.OneTimePassword && replaced.OneTimePassword != foreign.OneTimePassword {
		if status, _ := verify(replaced.OneTimePassword); status != http.StatusUnauthorized {
			t.Fatalf("the owner's replaced code answered %d", status)
		}
	}
	if status, message := verify(own.OneTimePassword); status != http.StatusOK {
		t.Fatalf("the owner's code after a stranger asked for one: %d %s", status, message)
	}
	if bound := db.SocialPlatformInfo.Query().OnlyX(t.Context()); bound.QueryUser().OnlyIDX(t.Context()) != "owner" {
		t.Fatal("the account was bound to the stranger")
	}
	if status, _ := verify(foreign.OneTimePassword); status != http.StatusConflict {
		t.Fatalf("the stranger's code on a bound account: %d", status)
	}

	// Every challenge allows its own five guesses, a new one starts over.
	issue("stranger")
	for range socialPlatformVerifyMaxAttempts {
		if status, _ := verify("wrong"); status != http.StatusUnauthorized {
			t.Fatalf("guess: %d", status)
		}
	}
	if status, message := verify("wrong"); status != http.StatusBadRequest || message != "too many verification attempts, please generate a new code" {
		t.Fatalf("sixth guess: %d %s", status, message)
	}
	issue("owner")
	if status, _ := verify("wrong"); status != http.StatusUnauthorized {
		t.Fatalf("guess after a new code: %d", status)
	}

	// The same code twice says nothing about the owner.
	keys := redis.KeyBuilder()
	for _, id := range []string{"owner", "stranger"} {
		record, err := encodeSocialVerificationChallenge(keys, "same", id, "status-"+id)
		if err != nil {
			t.Fatal(err)
		}
		if err := redis.SetCache(t.Context(), keys.BuildSocialVerificationChallengeKey("qq", "12345", id), record, time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if status, _ := verify("same"); status != http.StatusUnauthorized {
		t.Fatalf("a code of two users: %d", status)
	}
}

func TestSocialChallengeOwnersAreBoundedAndExpire(t *testing.T) {
	redis := newSocialRateLimitTestHelper(t).DBManager.Redis
	key := redis.KeyBuilder().BuildSocialVerificationOwnersKey("qq", "12345")
	start := time.Now()
	for i := range socialVerificationMaxOwners + 3 {
		if err := addSocialChallengeOwner(t.Context(), redis, "qq", "12345", "user-"+strconv.Itoa(i), start.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatal(err)
		}
	}
	owners := redis.Redis.ZRange(t.Context(), key, 0, -1).Val()
	if len(owners) != socialVerificationMaxOwners || owners[0] != "user-3" {
		t.Fatalf("%d owners from %s", len(owners), owners[0])
	}
	if err := addSocialChallengeOwner(t.Context(), redis, "qq", "12345", "later", start.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if owners := redis.Redis.ZRange(t.Context(), key, 0, -1).Val(); len(owners) != 1 || owners[0] != "later" {
		t.Fatalf("owners after an hour: %v", owners)
	}
	if ttl := redis.Redis.PTTL(t.Context(), key).Val(); ttl != socialPlatformVerifyTTL {
		t.Fatalf("lifetime of the owner set: %v", ttl)
	}
}
