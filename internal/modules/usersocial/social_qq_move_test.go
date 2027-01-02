package usersocial

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/mailnotify"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/authorizesocialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/socialplatforminfo"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"

	"entgo.io/ent"
	entsql "entgo.io/ent/dialect/sql"
	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	_ "github.com/lib/pq"
	goredis "github.com/redis/go-redis/v9"
)

const (
	movedNumber = "1029384756"
	formerOwner = "user-who-had-it"
	formerMail  = "had-it@example.test"
	newOwner    = "user-who-wants-it"
	thirdUser   = "third-user"

	askMove     = `{"qq":"1029384756","oneTimePassword":"012345"}`
	confirmMove = `{"qq":"1029384756","oneTimePassword":"012345","confirmMove":true}`

	answerCanMove    = `{"status":409,"message":"QQ binding already exists","updatedData":{"code":"qq_bound_elsewhere","canMove":true}}`
	answerNeedsAdmin = `{"status":409,"message":"QQ binding already exists","updatedData":{"code":"qq_move_needs_admin","canMove":false}}`
	answerUnlink     = `{"status":409,"message":"QQ binding already exists","updatedData":{"code":"qq_unlink_first","canMove":false}}`
	answerLinked     = `{"status":200,"message":"social platform verified","updatedData":{"socialPlatformInfo":{"platform":"qq","userId":"1029384756","verified":true}}}`
)

type qqMail struct {
	address string
	message harukiSMTP.Message
}

// qqMoveEnv is an account that has a QQ number and everything that belongs to it
// or to the account, one that wants the number, and a bystander.
type qqMoveEnv struct {
	*testing.T
	helper *harukiAPIHelper.HarukiToolboxRouterHelpers
	db     *postgresql.Client
	redis  *miniredis.Miniredis
	app    *fiber.App
	linkID int
	mails  chan qqMail
	// mailFailure is what the mail server answers.
	mailFailure error
}

func newQQMoveEnv(t *testing.T) *qqMoveEnv {
	db := enttest.Open(t, "sqlite3", "file:"+strings.ReplaceAll(t.Name(), "/", "_")+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() { _ = db.Close() })
	return newQQMoveEnvOn(t, db)
}

func newQQMoveEnvOn(t *testing.T, db *postgresql.Client) *qqMoveEnv {
	t.Helper()
	srv := miniredis.RunT(t)
	client := goredis.NewClient(&goredis.Options{Addr: srv.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	e := &qqMoveEnv{
		T: t, db: db, redis: srv, app: fiber.New(), mails: make(chan qqMail, 100),
		helper: &harukiAPIHelper.HarukiToolboxRouterHelpers{
			DBManager:  &database.HarukiToolboxDBManager{DB: db, Redis: &harukiRedis.HarukiRedisManager{Redis: client}},
			SMTPClient: &harukiSMTP.HarukiSMTPClient{},
		},
	}
	send := sendQQMovedMail
	sendQQMovedMail = func(_ *harukiSMTP.HarukiSMTPClient, address string, message harukiSMTP.Message) error {
		e.mails <- qqMail{address, message}
		return e.mailFailure
	}
	t.Cleanup(func() { sendQQMovedMail = send })

	ctx := t.Context()
	for id, mail := range map[string]string{formerOwner: formerMail, newOwner: "wants-it@example.test", thirdUser: "third@example.test"} {
		db.User.Create().SetID(id).SetName(id).SetEmail(mail).ExecX(ctx)
	}
	e.linkID = e.link(formerOwner, "qq", movedNumber)
	e.link(thirdUser, "qq", "5647382910")
	e.grant(formerOwner, 1)
	e.grant(formerOwner, 2)
	e.grant(thirdUser, 1)
	db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("7001").SetVerified(true).SetUserID(formerOwner).ExecX(ctx)
	db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("7002").SetVerified(true).SetUserID(newOwner).ExecX(ctx)
	db.GameAccountDataGrant.Create().SetOwnerUserID(formerOwner).SetGranteeUserID(thirdUser).
		SetServer("jp").SetGameUserID("7001").SetDataType("suite").SetExpiresAt(time.Now().Add(time.Hour)).ExecX(ctx)

	e.app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", c.Get("Test-Actor"))
		c.Locals("userRole", "user")
		return c.Next()
	})
	e.app.Post("/api/user/:id/social-platform/verify-qq-mail", handleVerifyQQMail(e.helper))
	e.app.Delete("/api/user/:id/social-platform/clear", handleClearSocialPlatform(e.helper))
	return e
}

func (e *qqMoveEnv) link(userID, platform, platformUserID string) int {
	return e.db.SocialPlatformInfo.Create().SetUserID(userID).SetPlatform(platform).SetPlatformUserID(platformUserID).SetVerified(true).SaveX(e.Context()).ID
}

func (e *qqMoveEnv) grant(userID string, slot int) {
	e.db.AuthorizeSocialPlatformInfo.Create().SetUserID(userID).SetPlatform("qq").SetPlatformUserID(fmt.Sprint(99990 + slot)).SetPlatformID(slot).ExecX(e.Context())
}

func (e *qqMoveEnv) codeKey(userID string) string {
	return e.helper.DBManager.Redis.KeyBuilder().BuildOwnedEmailVerifyKey(userID, movedNumber+"@qq.com")
}

// mailCode is a code that the user got at the mailbox of the number.
func (e *qqMoveEnv) mailCode(userID string) {
	e.Helper()
	if err := e.redis.Set(e.codeKey(userID), "generation-"+userID+":012345"); err != nil {
		e.Fatal(err)
	}
	e.redis.SetTTL(e.codeKey(userID), 5*time.Minute)
}

func (e *qqMoveEnv) send(method, userID, path, payload string) (int, string) {
	e.Helper()
	req := httptest.NewRequest(method, "/api/user/"+userID+"/social-platform/"+path, strings.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Test-Actor", userID)
	req.Header.Set("X-Request-ID", "client-of-"+userID)
	resp, err := e.app.Test(req, fiber.TestConfig{Timeout: 20 * time.Second})
	if err != nil {
		e.Error(err)
		return 0, ""
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		e.Error(err)
	}
	return resp.StatusCode, strings.TrimSpace(string(body))
}

func (e *qqMoveEnv) verify(userID, payload string) (int, string) {
	e.Helper()
	return e.send(http.MethodPost, userID, "verify-qq-mail", payload)
}

func (e *qqMoveEnv) want(userID, payload string, status int, answer string) {
	e.Helper()
	if got, body := e.verify(userID, payload); got != status || !strings.Contains(body, answer) {
		e.Fatalf("%s: %d %s, want %d %s", payload, got, body, status, answer)
	}
}

func (e *qqMoveEnv) owner() string {
	e.Helper()
	return e.db.SocialPlatformInfo.Query().Where(socialplatforminfo.PlatformUserIDEQ(movedNumber)).OnlyX(e.Context()).UserSocialPlatformInfo
}

// unmoved checks that the former owner has everything and nobody was told.
func (e *qqMoveEnv) unmoved(authorizations int) {
	e.Helper()
	if owner := e.owner(); owner != formerOwner {
		e.Errorf("the number belongs to %s", owner)
	}
	if grants := e.grants(formerOwner); grants != authorizations {
		e.Errorf("%d of %d social authorizations are left", grants, authorizations)
	}
	if entries := e.entries("user.social_platform.qq.moved_away"); len(entries) != 0 {
		e.Errorf("a move is in the log: %v", entries)
	}
	e.noMail()
}

func (e *qqMoveEnv) grants(userID string) int {
	return e.db.AuthorizeSocialPlatformInfo.Query().Where(authorizesocialplatforminfo.UserIDEQ(userID)).CountX(e.Context())
}

func (e *qqMoveEnv) entries(action string) []*postgresql.SystemLog {
	return e.db.SystemLog.Query().Where(systemlog.ActionEQ(action)).Order(systemlog.ByID()).AllX(e.Context())
}

func (e *qqMoveEnv) mail() qqMail {
	e.Helper()
	select {
	case mail := <-e.mails:
		return mail
	case <-time.After(5 * time.Second):
		e.Fatal("no mail was sent")
		return qqMail{}
	}
}

func (e *qqMoveEnv) noMail() {
	e.Helper()
	select {
	case mail := <-e.mails:
		e.Errorf("unexpected mail to %s: %s", mail.address, mail.message.Subject)
	case <-time.After(20 * time.Millisecond):
	}
}

// afterFirstLook runs change once, after the first look at who has the number
// and before the locks are taken.
func (e *qqMoveEnv) afterFirstLook(change func()) {
	var once sync.Once
	e.db.SocialPlatformInfo.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			value, err := next.Query(ctx, query)
			once.Do(change)
			return value, err
		})
	}))
}

func TestQQNumberMovesWithOneCodeAndAConfirmation(t *testing.T) {
	e := newQQMoveEnv(t)
	e.mailCode(newOwner)
	e.redis.FastForward(time.Minute)

	// The answer that the page knows already, and how to go on.
	status, asked := e.verify(newOwner, askMove)
	if status != http.StatusConflict || asked != answerCanMove {
		t.Fatalf("without confirmation: %d %s", status, asked)
	}
	e.unmoved(2)
	if code, err := e.redis.Get(e.codeKey(newOwner)); err != nil || !strings.HasSuffix(code, ":012345") {
		t.Fatalf("the code cannot be used again: %q, %v", code, err)
	}
	if left := e.redis.TTL(e.codeKey(newOwner)); left > 4*time.Minute {
		t.Fatalf("the code got a longer life: %s", left)
	}

	before := time.Now().Add(-time.Second)
	status, moved := e.verify(newOwner, confirmMove)
	if status != http.StatusOK || moved != answerLinked {
		t.Fatalf("with confirmation: %d %s", status, moved)
	}
	for _, secret := range []string{formerOwner, formerMail, "had-it"} {
		if strings.Contains(asked+moved, secret) {
			t.Errorf("an answer names %s", secret)
		}
	}

	link := e.db.SocialPlatformInfo.GetX(t.Context(), e.linkID)
	if link.UserSocialPlatformInfo != newOwner || !link.Verified || link.MovedAt == nil || link.MovedAt.Before(before) {
		t.Errorf("link = %v", link)
	}
	if e.grants(formerOwner) != 0 || e.grants(thirdUser) != 1 {
		t.Errorf("social authorizations: %d of the former owner, %d of a bystander", e.grants(formerOwner), e.grants(thirdUser))
	}
	// Everything else stays where it was.
	for uid, owner := range map[string]string{"7001": formerOwner, "7002": newOwner} {
		if !e.db.User.Query().Where(userSchema.IDEQ(owner)).QueryGameAccountBindings().ExistX(t.Context()) {
			t.Errorf("game account %s left %s", uid, owner)
		}
	}
	if grants := e.db.User.Query().Where(userSchema.IDEQ(formerOwner)).QueryGameAccountDataGrantsOwned().CountX(t.Context()); grants != 1 {
		t.Errorf("%d data grants of the former owner", grants)
	}

	mail := e.mail()
	if mail.address != formerMail || !strings.Contains(mail.message.Text, "10******56") {
		t.Errorf("mail to %s: %s", mail.address, mail.message.Text)
	}
	for _, private := range []string{movedNumber, newOwner, "wants-it", "verify"} {
		if strings.Contains(mail.message.Subject+mail.message.Text+mail.message.HTML, private) {
			t.Errorf("the mail contains %s", private)
		}
	}

	// The code is used up, and there is only the one mail.
	e.want(newOwner, confirmMove, http.StatusBadRequest, "verification code expired or not found")
	e.noMail()

	own := e.entries("user.social_platform.qq.verify")
	if len(own) != 3 {
		t.Fatalf("%d entries of the new owner", len(own))
	}
	if own[0].Metadata["reason"] != "social_platform_conflict" || own[1].Metadata["reason"] != "moved" || string(own[1].Result) != harukiAPIHelper.SystemLogResultSuccess ||
		own[1].Metadata["previousOwnerUserID"] != formerOwner || *own[1].ActorUserID != newOwner || own[2].Metadata["previousOwnerUserID"] != nil {
		t.Errorf("entries of the new owner: %v, %v, %v", own[0].Metadata, own[1].Metadata, own[2].Metadata)
	}
	// Its owner sees the action, its time, result and metadata.
	away := e.entries("user.social_platform.qq.moved_away")
	if len(away) != 1 || *away[0].TargetType != "user" || *away[0].TargetID != formerOwner || away[0].ActorUserID != nil || string(away[0].ActorType) != "system" {
		t.Fatalf("entries of the former owner: %v", away)
	}
	if len(away[0].Metadata) != 2 || away[0].Metadata["reason"] != "moved_to_another_account" || away[0].Metadata["deletedGrants"] != 2.0 {
		t.Errorf("metadata of the former owner: %v", away[0].Metadata)
	}
	if strings.Contains(away[0].String(), newOwner) || away[0].IP != nil || away[0].Path != nil {
		t.Errorf("the entry of the former owner names the new one: %v", away[0])
	}
	if away[0].RequestID == nil || *away[0].RequestID != *own[1].RequestID {
		t.Error("nothing leads from one entry to the other")
	}
}

func TestQQNumberMovesOnlyWithItsOwnNewCode(t *testing.T) {
	e := newQQMoveEnv(t)
	wrong := strings.Replace(confirmMove, "012345", "999999", 1)
	e.want(newOwner, confirmMove, http.StatusBadRequest, "verification code expired or not found")

	// A code is for one user and one number.
	e.mailCode(thirdUser)
	e.want(newOwner, confirmMove, http.StatusBadRequest, "verification code expired or not found")
	e.redis.Del(e.codeKey(thirdUser))
	other := e.helper.DBManager.Redis.KeyBuilder().BuildOwnedEmailVerifyKey(newOwner, "1029384757@qq.com")
	if err := e.redis.Set(other, "generation:012345"); err != nil {
		t.Fatal(err)
	}
	e.want(newOwner, confirmMove, http.StatusBadRequest, "verification code expired or not found")

	// Five wrong codes, with or without a right one in between, end it.
	e.mailCode(newOwner)
	for range 3 {
		e.want(newOwner, wrong, http.StatusBadRequest, "invalid verification code")
	}
	e.want(newOwner, askMove, http.StatusConflict, answerCanMove)
	for range 2 {
		e.want(newOwner, wrong, http.StatusBadRequest, "invalid verification code")
	}
	e.want(newOwner, confirmMove, http.StatusBadRequest, "too many verification attempts")

	e.redis.FlushAll()
	e.mailCode(newOwner)
	e.want(newOwner, askMove, http.StatusConflict, answerCanMove)
	e.redis.FastForward(5*time.Minute + time.Second)
	e.want(newOwner, confirmMove, http.StatusBadRequest, "verification code expired or not found")
	e.unmoved(2)
}

func TestQQNumberThatMustNotMove(t *testing.T) {
	const day = 24 * time.Hour
	old := func(e *qqMoveEnv) *postgresql.UserUpdateOne { return e.db.User.UpdateOneID(formerOwner) }
	movedAgo := func(age time.Duration) func(*qqMoveEnv) {
		return func(e *qqMoveEnv) {
			e.db.SocialPlatformInfo.UpdateOneID(e.linkID).SetMovedAt(time.Now().Add(-age)).ExecX(e.Context())
		}
	}
	for _, tc := range []struct {
		name    string
		prepare func(*qqMoveEnv)
		answer  string
		log     any
	}{
		{"banned", func(e *qqMoveEnv) { old(e).SetBanned(true).SetBanReason("fixture reason").ExecX(e.Context()) }, answerNeedsAdmin, "previous_owner_banned"},
		{"admin", func(e *qqMoveEnv) { old(e).SetRole(userSchema.RoleAdmin).ExecX(e.Context()) }, answerNeedsAdmin, "previous_owner_admin"},
		{"super admin", func(e *qqMoveEnv) { old(e).SetRole(userSchema.RoleSuperAdmin).ExecX(e.Context()) }, answerNeedsAdmin, "previous_owner_admin"},
		{"moved lately", movedAgo(30*day - time.Minute), answerNeedsAdmin, "moved_recently"},
		{"moved long ago", movedAgo(30*day + time.Minute), "", nil},
		{"another link", func(e *qqMoveEnv) { e.link(newOwner, "discord", "77") }, answerUnlink, nil},
		{"another link, in vain", func(e *qqMoveEnv) {
			e.link(newOwner, "discord", "77")
			old(e).SetBanned(true).ExecX(e.Context())
		}, answerNeedsAdmin, "previous_owner_banned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newQQMoveEnv(t)
			tc.prepare(e)
			e.mailCode(newOwner)
			if tc.answer == "" {
				e.want(newOwner, confirmMove, http.StatusOK, answerLinked)
				if e.owner() != newOwner {
					t.Error("the number did not move")
				}
				e.mail()
				return
			}
			// It is the same answer before and after the confirmation, and it
			// leaves the code alone.
			for _, payload := range []string{askMove, confirmMove, confirmMove} {
				if status, body := e.verify(newOwner, payload); status != http.StatusConflict || body != tc.answer {
					t.Errorf("%s: %d %s", payload, status, body)
				}
			}
			e.unmoved(2)
			for _, entry := range e.entries("user.social_platform.qq.verify") {
				if entry.Metadata["moveRefusal"] != tc.log || entry.Metadata["reason"] != "social_platform_conflict" || entry.Metadata["previousOwnerUserID"] != nil {
					t.Errorf("log entry = %v", entry.Metadata)
				}
			}
		})
	}
}

func TestQQNumberOfADeletedAccountIsFree(t *testing.T) {
	for _, when := range []string{"before the confirmation", "before the lock"} {
		t.Run(when, func(t *testing.T) {
			e := newQQMoveEnv(t)
			e.mailCode(newOwner)
			e.want(newOwner, askMove, http.StatusConflict, answerCanMove)
			remove := func() { e.db.User.DeleteOneID(formerOwner).ExecX(t.Context()) }
			if when == "before the lock" {
				e.afterFirstLook(remove)
			} else {
				remove()
			}
			e.want(newOwner, confirmMove, http.StatusOK, answerLinked)
			link := e.db.SocialPlatformInfo.Query().Where(socialplatforminfo.PlatformUserIDEQ(movedNumber)).OnlyX(t.Context())
			if link.UserSocialPlatformInfo != newOwner || link.MovedAt != nil {
				t.Errorf("link = %v", link)
			}
			e.noMail()
			if entries := e.entries("user.social_platform.qq.verify"); entries[1].Metadata["reason"] != "ok" {
				t.Errorf("log entry = %v", entries[1].Metadata)
			}
		})
	}
}

// What the first look found is not what counts.
func TestQQMoveLooksAgainUnderTheLocks(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*qqMoveEnv)
		status int
		answer string
		owner  string
	}{
		{"the user is banned", func(e *qqMoveEnv) {
			e.db.User.UpdateOneID(newOwner).SetBanned(true).SetBanReason("fixture reason").ExecX(e.Context())
		}, http.StatusForbidden, "Your account has been banned: fixture reason", formerOwner},
		{"the owner is banned", func(e *qqMoveEnv) {
			e.db.User.UpdateOneID(formerOwner).SetBanned(true).ExecX(e.Context())
		}, http.StatusConflict, answerNeedsAdmin, formerOwner},
		{"the owner becomes an admin", func(e *qqMoveEnv) {
			e.db.User.UpdateOneID(formerOwner).SetRole(userSchema.RoleAdmin).ExecX(e.Context())
		}, http.StatusConflict, answerNeedsAdmin, formerOwner},
		// The lock of that owner is not held, so the user is asked again.
		{"somebody else has it now", func(e *qqMoveEnv) {
			e.db.SocialPlatformInfo.DeleteOneID(e.linkID).ExecX(e.Context())
			e.db.User.Create().SetID("fourth").SetName("fourth").SetEmail("fourth@example.test").ExecX(e.Context())
			e.link("fourth", "qq", movedNumber)
		}, http.StatusConflict, answerCanMove, "fourth"},
		{"it has moved", func(e *qqMoveEnv) {
			e.db.SocialPlatformInfo.UpdateOneID(e.linkID).SetUserID("fifth").SetMovedAt(time.Now()).ExecX(e.Context())
		}, http.StatusConflict, answerNeedsAdmin, "fifth"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newQQMoveEnv(t)
			e.db.User.Create().SetID("fifth").SetName("fifth").SetEmail("fifth@example.test").ExecX(t.Context())
			e.mailCode(newOwner)
			e.afterFirstLook(func() { tc.change(e) })
			e.want(newOwner, confirmMove, tc.status, tc.answer)
			if owner := e.owner(); owner != tc.owner || e.grants(formerOwner) != 2 {
				t.Errorf("the number belongs to %s, and %d authorizations are left", owner, e.grants(formerOwner))
			}
			e.noMail()
			if code, err := e.redis.Get(e.codeKey(newOwner)); err != nil || !strings.HasSuffix(code, ":012345") {
				t.Errorf("the code cannot be used again: %q, %v", code, err)
			}
		})
	}
}

func TestQQNumberMovesWithoutItsMail(t *testing.T) {
	t.Run("refused by the server", func(t *testing.T) {
		e := newQQMoveEnv(t)
		e.mailFailure = errors.New("fixture outage")
		e.mailCode(newOwner)
		e.want(newOwner, confirmMove, http.StatusOK, answerLinked)
		e.mail()
		if owner := e.owner(); owner != newOwner {
			t.Errorf("the number belongs to %s", owner)
		}
	})
	t.Run("none configured", func(t *testing.T) {
		e := newQQMoveEnv(t)
		e.helper.SMTPClient = nil
		e.mailCode(newOwner)
		e.want(newOwner, confirmMove, http.StatusOK, answerLinked)
		if owner := e.owner(); owner != newOwner {
			t.Errorf("the number belongs to %s", owner)
		}
	})
	// Nobody moves a number unnoticed by filling the queue first.
	t.Run("full queue", func(t *testing.T) {
		e := newQQMoveEnv(t)
		e.mailCode(newOwner)
		var others []*mailnotify.Reservation
		for place := mailnotify.Reserve(); place != nil; place = mailnotify.Reserve() {
			others = append(others, place)
		}
		e.want(newOwner, confirmMove, http.StatusServiceUnavailable, "try again later")
		e.unmoved(2)
		for _, place := range others {
			place.Cancel()
		}
		e.want(newOwner, confirmMove, http.StatusOK, answerLinked)
		e.mail()
	})
}

// The races need the locks and the transactions of the real database.
func TestQQMovePostgres(t *testing.T) {
	const rounds = 20
	dsn := pgtest.Schema(t, "HARUKI_TEST_UPLOAD_ANALYTICS_DSN")
	conn, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	conn.SetMaxOpenConns(30)
	db := postgresql.NewClient(postgresql.Driver(entsql.OpenDB("postgres", conn)))
	if err := db.Schema.Create(t.Context()); err != nil {
		t.Fatal(err)
	}
	e := newQQMoveEnvOn(t, db)
	ctx := t.Context()

	// A move looks at the link twice: first without locks, then under them.
	looks := make(chan struct{}, 100)
	db.SocialPlatformInfo.Intercept(ent.InterceptFunc(func(next ent.Querier) ent.Querier {
		return ent.QuerierFunc(func(ctx context.Context, query ent.Query) (ent.Value, error) {
			value, err := next.Query(ctx, query)
			select {
			case looks <- struct{}{}:
			default:
			}
			return value, err
		})
	}))
	// In every other round what stands against the move begins when the move has
	// its locks, and otherwise together with the request.
	begin := func(round int) {
		for range round % 2 * 2 {
			select {
			case <-looks:
			case <-time.After(5 * time.Second):
				t.Error("the move did not get as far as its locks")
			}
		}
	}

	reset := func() {
		db.SocialPlatformInfo.Delete().ExecX(ctx)
		db.AuthorizeSocialPlatformInfo.Delete().ExecX(ctx)
		db.SystemLog.Delete().ExecX(ctx)
		db.User.Update().SetBanned(false).ExecX(ctx)
		// As an earlier version of the backend stores a link.
		if _, err := conn.ExecContext(ctx, `INSERT INTO social_platform_infos (platform, platform_user_id, verified, user_social_platform_info) VALUES ('qq', $1, true, $2)`, movedNumber, formerOwner); err != nil {
			t.Fatal(err)
		}
		e.grant(formerOwner, 1)
		e.redis.FlushAll()
		e.mailCode(newOwner)
		e.mailCode(thirdUser)
		for len(looks) > 0 {
			<-looks
		}
	}
	together := func(actions ...func()) {
		start := make(chan struct{})
		var group sync.WaitGroup
		for _, action := range actions {
			group.Go(func() {
				<-start
				action()
			})
		}
		close(start)
		group.Wait()
	}
	owners := func() int {
		count, err := db.SocialPlatformInfo.Query().Where(socialplatforminfo.PlatformUserIDEQ(movedNumber)).Count(ctx)
		if err != nil {
			t.Error(err)
		}
		return count
	}

	t.Run("two users", func(t *testing.T) {
		for range rounds {
			reset()
			var answers [2]string
			var done atomic.Bool
			var watch sync.WaitGroup
			watch.Go(func() {
				for !done.Load() {
					if count := owners(); count != 1 {
						t.Errorf("%d accounts have the number", count)
					}
				}
			})
			together(
				func() { _, answers[0] = e.verify(newOwner, confirmMove) },
				func() { _, answers[1] = e.verify(thirdUser, confirmMove) },
			)
			done.Store(true)
			watch.Wait()
			winner := e.owner()
			if want := map[string][2]string{
				newOwner:  {answerLinked, answerNeedsAdmin},
				thirdUser: {answerNeedsAdmin, answerLinked},
			}[winner]; answers != want {
				t.Fatalf("%s has the number, answers %v", winner, answers)
			}
			if mail := e.mail(); mail.address != formerMail {
				t.Errorf("mail to %s", mail.address)
			}
			e.noMail()
			if away := e.entries("user.social_platform.qq.moved_away"); len(away) != 1 || *away[0].TargetID != formerOwner {
				t.Fatalf("moves in the log: %v", away)
			}
			if e.grants(formerOwner) != 0 {
				t.Error("the authorizations of the former owner are left")
			}
		}
	})

	t.Run("the owner unlinks it", func(t *testing.T) {
		for round := range rounds {
			reset()
			var status, cleared int
			var answer string
			together(
				func() { status, answer = e.verify(newOwner, confirmMove) },
				func() {
					begin(round)
					cleared, _ = e.send(http.MethodDelete, formerOwner, "clear", "")
				},
			)
			if status != http.StatusOK || answer != answerLinked || e.owner() != newOwner || owners() != 1 || e.grants(formerOwner) != 0 {
				t.Fatalf("%d %s, %s has the number, %d authorizations", status, answer, e.owner(), e.grants(formerOwner))
			}
			// Whoever was first decides whether the number moved or was free.
			away := len(e.entries("user.social_platform.qq.moved_away"))
			switch {
			case cleared == http.StatusOK && away == 0 && round%2 == 0:
				e.noMail()
			case cleared == http.StatusBadRequest && away == 1:
				e.mail()
			default:
				t.Fatalf("round %d: unlinking answered %d, and the log has %d moves", round, cleared, away)
			}
		}
	})

	for banned, refused := range map[string]int{newOwner: http.StatusForbidden, formerOwner: http.StatusConflict} {
		t.Run("ban of "+banned, func(t *testing.T) {
			for round := range rounds {
				reset()
				var status int
				ownerAfterBan := ""
				together(
					func() { status, _ = e.verify(newOwner, confirmMove) },
					func() {
						begin(round)
						// This is how a ban waits for what the user is doing.
						db.User.UpdateOneID(banned).SetBanned(true).ExecX(ctx)
						release, err := db.LockUserMutations(ctx, banned)
						if err != nil {
							t.Error(err)
							return
						}
						release()
						ownerAfterBan = e.owner()
					},
				)
				switch owner := e.owner(); {
				case owner != ownerAfterBan:
					t.Fatalf("the number went from %s to %s after the ban", ownerAfterBan, owner)
				case owner == newOwner && status == http.StatusOK:
					e.mail()
				case owner == formerOwner && status == refused && round%2 == 0:
					e.unmoved(1)
				default:
					t.Fatalf("round %d: %s has the number, answer %d", round, owner, status)
				}
			}
		})
	}

	// Nobody has the number: the faster one gets it, and the other is asked.
	t.Run("two users and a free number", func(t *testing.T) {
		for range rounds {
			reset()
			db.SocialPlatformInfo.Delete().ExecX(ctx)
			var answers [2]string
			together(
				func() { _, answers[0] = e.verify(newOwner, askMove) },
				func() { _, answers[1] = e.verify(thirdUser, askMove) },
			)
			if want := map[string][2]string{
				newOwner:  {answerLinked, answerCanMove},
				thirdUser: {answerCanMove, answerLinked},
			}[e.owner()]; answers != want {
				t.Fatalf("%s has the number, answers %v", e.owner(), answers)
			}
		}
		e.noMail()
	})

	// A code works for one change, also for two requests at the same time.
	t.Run("one code twice", func(t *testing.T) {
		for range rounds {
			reset()
			var statuses [2]int
			together(
				func() { statuses[0], _ = e.verify(newOwner, confirmMove) },
				func() { statuses[1], _ = e.verify(newOwner, confirmMove) },
			)
			if statuses != [2]int{http.StatusOK, http.StatusBadRequest} && statuses != [2]int{http.StatusBadRequest, http.StatusOK} {
				t.Fatalf("answers %v", statuses)
			}
			e.mail()
			e.noMail()
		}
	})
}
