package harukibotneo

import (
	"context"
	json "encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/neopg/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	toolboxtest "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
	goredis "github.com/redis/go-redis/v9"
)

func TestRecordInvalidVerificationAttemptUsesAtomicLimit(t *testing.T) {
	server, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run() error: %v", err)
	}
	t.Cleanup(server.Close)

	client := goredis.NewClient(&goredis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	manager := &harukiRedis.HarukiRedisManager{Redis: client}
	ctx := context.Background()
	const attemptKey = "bot:verify:attempt:test"
	const codeKey = "bot:verify:code:test"
	if err := manager.SetCache(ctx, codeKey, "123456", verifyCodeTTL); err != nil {
		t.Fatalf("seed verification code: %v", err)
	}

	for attempt := 1; attempt <= maxVerifyAttempts; attempt++ {
		limited, err := recordInvalidVerificationAttempt(ctx, manager, attemptKey, codeKey, "123456")
		if err != nil {
			t.Fatalf("attempt %d returned error: %v", attempt, err)
		}
		if limited {
			t.Fatalf("attempt %d was limited before maxVerifyAttempts", attempt)
		}
	}

	limited, err := recordInvalidVerificationAttempt(ctx, manager, attemptKey, codeKey, "123456")
	if err != nil {
		t.Fatalf("over-limit attempt returned error: %v", err)
	}
	if !limited {
		t.Fatal("over-limit attempt was not rejected")
	}
	if exists := server.Exists(codeKey); exists {
		t.Fatal("verification code remained after too many attempts")
	}
	if got, err := server.Get(attemptKey); err != nil || got != "6" {
		t.Fatalf("attempt counter after invalidation = %q, %v; want 6 retained until TTL", got, err)
	}
}

func TestRecordInvalidVerificationAttemptCannotResetUnderConcurrency(t *testing.T) {
	server, err := miniredis.Run()
	if err != nil {
		t.Fatalf("miniredis.Run() error: %v", err)
	}
	t.Cleanup(server.Close)

	client := goredis.NewClient(&goredis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	manager := &harukiRedis.HarukiRedisManager{Redis: client}
	ctx := context.Background()
	const attemptKey = "bot:verify:attempt:concurrent"
	const codeKey = "bot:verify:code:concurrent"
	if err := manager.SetCache(ctx, codeKey, "123456", verifyCodeTTL); err != nil {
		t.Fatalf("seed verification code: %v", err)
	}

	const requests = 32
	start := make(chan struct{})
	var ready sync.WaitGroup
	var finished sync.WaitGroup
	var allowed atomic.Int64
	var limited atomic.Int64
	var failed atomic.Int64
	ready.Add(requests)
	finished.Add(requests)
	for range requests {
		go func() {
			defer finished.Done()
			ready.Done()
			<-start
			wasLimited, err := recordInvalidVerificationAttempt(ctx, manager, attemptKey, codeKey, "123456")
			switch {
			case err != nil:
				failed.Add(1)
			case wasLimited:
				limited.Add(1)
			default:
				allowed.Add(1)
			}
		}()
	}
	ready.Wait()
	close(start)
	finished.Wait()

	if failed.Load() != 0 {
		t.Fatalf("concurrent attempt errors = %d, want 0", failed.Load())
	}
	if got := allowed.Load(); got != int64(maxVerifyAttempts) {
		t.Fatalf("concurrent attempts below limit = %d, want exactly %d", got, maxVerifyAttempts)
	}
	if got := limited.Load(); got != requests-int64(maxVerifyAttempts) {
		t.Fatalf("concurrent limited attempts = %d, want %d", got, requests-int64(maxVerifyAttempts))
	}
	if got, err := server.Get(attemptKey); err != nil || got != "32" {
		t.Fatalf("final atomic counter = %q, %v; want 32", got, err)
	}
	if server.Exists(codeKey) {
		t.Fatal("verification code remained after concurrent limit was exceeded")
	}
}

func TestBotVerificationUsesIndependentActorAndRecipientBudgets(t *testing.T) {
	server := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	keys := harukiRedis.NewKeyBuilder("fixture")
	if keys.BuildBotVerifyCodeKey("first", "123") == keys.BuildBotVerifyCodeKey("other", "123") {
		t.Fatal("verification codes share state across actors")
	}
	if keys.BuildBotRegisterRateLimitUserKey("first") == keys.BuildBotRegisterRateLimitUserKey("other") {
		t.Fatal("pre-proof register limits share state across actors")
	}
	redisKeys := []string{"ip", "recipient"}
	if err := client.Set(t.Context(), redisKeys[0], sendMailIPLimit, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	limitedBy, err := client.Eval(t.Context(), sendMailRateLimitScript, redisKeys, sendMailIPLimit, sendMailTargetLimit, 60000).Int64()
	if err != nil || limitedBy != rateLimitLimitedByIP || server.Exists(redisKeys[1]) {
		t.Fatalf("rejected sender spent recipient budget: %v, %v", limitedBy, err)
	}
}

func TestBotRegistrationUsesActorScopedVerification(t *testing.T) {
	server := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	botDB := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = botDB.Close() })
	manager := &harukiRedis.HarukiRedisManager{Redis: client}
	helper := &api.HarukiToolboxRouterHelpers{
		DBManager:              &database.HarukiToolboxDBManager{BotDB: botDB, Redis: manager},
		BotRegistrationEnabled: true,
		BotCredentialSignToken: "fixture-signing-token",
		SMTPClient:             &harukiSMTP.HarukiSMTPClient{Addr: "invalid-smtp-address", From: "test@example.test"},
	}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", c.Get("Fixture-Actor"))
		return c.Next()
	})
	app.Post("/register", handleRegister(helper))
	app.Post("/mail", handleSendMail(helper))
	post := func(path, actor, body string, want int) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		if actor != "" {
			req.Header.Set("Fixture-Actor", actor)
		}
		resp, err := app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s as %q returned %d, want %d", path, actor, resp.StatusCode, want)
		}
	}
	const registration = `{"qq_number":123,"verification_code":"123456"}`
	const email = `{"qq_number":123}`
	post("/register", "", registration, http.StatusUnauthorized)
	post("/mail", "", email, http.StatusUnauthorized)
	key := manager.KeyBuilder().BuildBotVerifyCodeKey("owner", "123")
	if err := manager.SetCache(t.Context(), key, "owner-challenge.123456", verifyCodeTTL); err != nil {
		t.Fatal(err)
	}
	for range registerActorLimit {
		post("/register", "other-actor", registration, http.StatusBadRequest)
	}
	post("/register", "other-actor", registration, http.StatusTooManyRequests)
	post("/mail", "other-actor", email, http.StatusInternalServerError)
	otherCode := manager.KeyBuilder().BuildBotVerifyCodeKey("other-actor", "123")
	targetBudget := manager.KeyBuilder().BuildBotSendMailRateLimitTargetKey("123")
	pairBudget := manager.KeyBuilder().BuildBotSendMailRateLimitPairKey("other-actor", "123")
	if server.Exists(otherCode) || server.Exists(targetBudget) || server.Exists(pairBudget) || !server.Exists(key) {
		t.Fatal("failed mail did not roll back its own challenge and budget")
	}
	post("/register", "owner", registration, http.StatusCreated)
	post("/register", "owner", registration, http.StatusBadRequest)
	if server.Exists(key) || botDB.User.Query().CountX(t.Context()) != 1 {
		t.Fatal("successful registration did not consume the user's verification challenge")
	}
}

func TestBotMailLimitsTheUserAndRefundsOnlyUnsentMail(t *testing.T) {
	server := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	botDB := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = botDB.Close() })
	db := toolboxtest.Open(t, "sqlite3", "file:"+t.Name()+"-toolbox?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	manager := &harukiRedis.HarukiRedisManager{Redis: client}
	helper := &api.HarukiToolboxRouterHelpers{
		DBManager:              &database.HarukiToolboxDBManager{DB: db, BotDB: botDB, Redis: manager},
		BotRegistrationEnabled: true,
	}
	var outcome error
	app := fiber.New()
	app.Post("/mail", func(c fiber.Ctx) error {
		c.Locals("userID", "owner")
		return c.Next()
	}, sendMailHandler(helper, func([]string, harukiSMTP.Message, string) error { return outcome }))
	qq := 1000
	send := func(want int) (string, http.Header) {
		t.Helper()
		qq++
		req := httptest.NewRequest(http.MethodPost, "/mail", strings.NewReader(`{"qq_number":`+strconv.Itoa(qq)+`}`))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		resp, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("mail to %d: %d %s, want %d", qq, resp.StatusCode, body, want)
		}
		return string(body), resp.Header
	}
	spent := func() string {
		value, err := client.Get(t.Context(), manager.KeyBuilder().BuildBotSendMailRateLimitActorKey("owner")).Result()
		if err != nil {
			return "none"
		}
		return value
	}
	hasCode := func() bool {
		return server.Exists(manager.KeyBuilder().BuildBotVerifyCodeKey("owner", strconv.Itoa(qq)))
	}

	outcome = fmt.Errorf("%w: refused", harukiSMTP.ErrMessageNotAccepted)
	send(http.StatusInternalServerError)
	if spent() != "none" || hasCode() {
		t.Fatalf("a mail that was not sent counted %s, code kept: %v", spent(), hasCode())
	}
	outcome = fmt.Errorf("%w: %w", harukiSMTP.ErrRecipientRefused, harukiSMTP.ErrMessageNotAccepted)
	if body, _ := send(http.StatusUnprocessableEntity); !strings.Contains(body, api.MessageMailboxRefused) {
		t.Fatalf("a refused mailbox: %s", body)
	}
	if spent() != "none" || hasCode() {
		t.Fatalf("a refused mail counted %s, code kept: %v", spent(), hasCode())
	}
	// The connection broke after the message: it may well arrive.
	outcome = io.ErrUnexpectedEOF
	send(http.StatusInternalServerError)
	if spent() != "1" || !hasCode() {
		t.Fatalf("a mail that may have been sent counted %s, code kept: %v", spent(), hasCode())
	}
	outcome = nil
	for range sendMailActorLimit - 1 {
		send(http.StatusOK)
	}
	body, header := send(http.StatusTooManyRequests)
	if !strings.Contains(body, "too many verification emails sent by this user") || header.Get("Retry-After") == "" || hasCode() {
		t.Fatalf("over the limit of a user: %s, %v", body, header)
	}
	server.FastForward(sendMailRateLimitWindow)
	send(http.StatusOK)

	// Support sees what became of each mail, and nothing of the mail.
	var reasons []any
	for _, entry := range db.SystemLog.Query().Order(systemlog.ByID()).AllX(t.Context()) {
		if entry.Action != mailnotify.RecordBotCode || *entry.TargetID != "owner" || strings.Contains(entry.String(), "@") || strings.Contains(entry.String(), `"10`) {
			t.Errorf("entry = %v", entry)
		}
		reasons = append(reasons, entry.Metadata["reason"])
	}
	want := slices.Concat([]any{"mail_failed", "mailbox_refused", "mail_failed"}, slices.Repeat([]any{"ok"}, sendMailActorLimit))
	if !slices.Equal(reasons, want) {
		t.Errorf("reasons = %v, want %v", reasons, want)
	}
}

// One user cannot use up the allowance of a QQ: its owner still gets a code.
func TestBotMailLimitLeavesTheRecipientTheirOwn(t *testing.T) {
	server := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	helper := &api.HarukiToolboxRouterHelpers{DBManager: &database.HarukiToolboxDBManager{Redis: &harukiRedis.HarukiRedisManager{Redis: client}}}
	app := fiber.New()
	app.Post("/:actor", func(c fiber.Ctx) error {
		limited, key, message, err := checkSendMailRateLimit(c, helper, sendMailRateLimitKeys(helper, "192.0.2.1", "123", c.Params("actor")))
		if err != nil {
			return err
		}
		if limited {
			return respondRateLimited(c, key, message, helper, sendMailRateLimitWindow)
		}
		return c.SendStatus(http.StatusOK)
	})
	send := func(actor string, times, want int) {
		t.Helper()
		for range times {
			resp, err := app.Test(httptest.NewRequest(http.MethodPost, "/"+actor, nil))
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != want || want != http.StatusOK && !strings.Contains(string(body), "too many verification emails sent to this QQ") {
				t.Fatalf("%s: %d %s, want %d", actor, resp.StatusCode, body, want)
			}
		}
	}
	send("first", sendMailPairLimit, http.StatusOK)
	send("first", 5, http.StatusTooManyRequests)
	send("owner", 1, http.StatusOK)
	send("owner", sendMailTargetLimit-sendMailPairLimit-1, http.StatusOK)
	send("third", 1, http.StatusTooManyRequests)
}

type sentMail struct {
	to  string
	msg harukiSMTP.Message
}

func newRegisterFixture(t *testing.T) (post func(actor, code string) *http.Response, manager *harukiRedis.HarukiRedisManager, db *postgresql.Client, mails chan sentMail) {
	t.Helper()
	client := goredis.NewClient(&goredis.Options{Addr: miniredis.RunT(t).Addr()})
	t.Cleanup(func() { _ = client.Close() })
	botDB := enttest.Open(t, "sqlite3", "file:"+t.Name()+"-bot?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = botDB.Close() })
	db = toolboxtest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	manager = &harukiRedis.HarukiRedisManager{Redis: client}
	helper := &api.HarukiToolboxRouterHelpers{
		DBManager:              &database.HarukiToolboxDBManager{DB: db, BotDB: botDB, Redis: manager},
		BotRegistrationEnabled: true,
		BotCredentialSignToken: "fixture-signing-token",
	}
	mails = make(chan sentMail, 4)
	app := fiber.New()
	app.Post("/register", func(c fiber.Ctx) error {
		c.Locals("userID", c.Get("Fixture-Actor"))
		return c.Next()
	}, registerHandler(helper, func(to []string, msg harukiSMTP.Message, _ string) error {
		mails <- sentMail{strings.Join(to, ","), msg}
		return nil
	}))
	return func(actor, code string) *http.Response {
		t.Helper()
		if err := manager.SetCache(t.Context(), manager.KeyBuilder().BuildBotVerifyCodeKey(actor, "123"), actor+"-challenge.123456", verifyCodeTTL); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/register", strings.NewReader(`{"qq_number":123,"verification_code":"`+code+`"}`))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		req.Header.Set("Fixture-Actor", actor)
		resp, err := app.Test(req, fiber.TestConfig{Timeout: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}, manager, db, mails
}

// The owner of the QQ learns that the credential of their bot was replaced, and
// the log says by whom.
func TestCredentialResetIsMailedAndLogged(t *testing.T) {
	post, _, db, mails := newRegisterFixture(t)
	if resp := post("owner", "123456"); resp.StatusCode != http.StatusCreated {
		t.Fatalf("registration answered %d", resp.StatusCode)
	}
	resp := post("somebody-else", "123456")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("reset answered %d", resp.StatusCode)
	}
	var answer struct {
		UpdatedData registrationResultData `json:"updatedData"`
	}
	if err := json.UnmarshalRead(resp.Body, &answer); err != nil || answer.UpdatedData.Credential == "" {
		t.Fatalf("reset answered %+v, %v", answer, err)
	}
	select {
	case mail := <-mails:
		if mail.to != "123@qq.com" || !strings.Contains(mail.msg.Text, answer.UpdatedData.BotID) || !strings.Contains(mail.msg.Text, "凭据已重置") {
			t.Fatalf("mail to %s: %s", mail.to, mail.msg.Text)
		}
		if strings.Contains(mail.msg.Text+mail.msg.HTML, answer.UpdatedData.Credential) {
			t.Fatal("the mail carries the credential")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nobody told the owner of the QQ")
	}
	logs := db.SystemLog.Query().Where(systemlog.ActionEQ("user.bot.credential.issue")).Order(systemlog.ByID()).AllX(t.Context())
	if len(logs) != 2 {
		t.Fatalf("log entries = %v", logs)
	}
	for i, want := range []struct {
		actor string
		reset bool
	}{{"owner", false}, {"somebody-else", true}} {
		if entry := logs[i]; entry.ActorUserID == nil || *entry.ActorUserID != want.actor || entry.Result != systemlog.ResultSuccess ||
			entry.Metadata["reset"] != want.reset || entry.Metadata["botId"] != answer.UpdatedData.BotID {
			t.Errorf("log entry %d = %v, want %+v", i, entry, want)
		}
	}
	if len(mails) != 0 {
		t.Fatal("the first registration sent a notice, too")
	}
}

func TestRegistrationRefusesOverTheLimitOfAllUsers(t *testing.T) {
	post, manager, _, _ := newRegisterFixture(t)
	if resp := post("owner", "654321"); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("a wrong code answered %d", resp.StatusCode)
	}
	misses := manager.KeyBuilder().BuildMailCodeMissKey()
	if count, err := manager.Redis.Get(t.Context(), misses).Result(); err != nil || count != "1" {
		t.Fatalf("misses of all users = %q, %v", count, err)
	}
	if err := manager.Redis.Set(t.Context(), misses, 1_000_000, time.Hour).Err(); err != nil {
		t.Fatal(err)
	}
	for _, code := range []string{"654321", "123456"} {
		if resp := post("owner", code); resp.StatusCode != http.StatusTooManyRequests || resp.Header.Get("Retry-After") != "3600" {
			t.Fatalf("%s answered %d over the limit of all users, retry after %q", code, resp.StatusCode, resp.Header.Get("Retry-After"))
		}
	}
	if err := manager.Redis.Del(t.Context(), misses).Err(); err != nil {
		t.Fatal(err)
	}
	if resp := post("owner", "123456"); resp.StatusCode != http.StatusCreated {
		t.Fatalf("the right code answered %d after the window", resp.StatusCode)
	}
}
