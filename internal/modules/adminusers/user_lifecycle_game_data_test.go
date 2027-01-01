package adminusers

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/gamebindings"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticket"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/ticketmessage"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"entgo.io/ent"
	"github.com/gofiber/fiber/v3"
	goredis "github.com/redis/go-redis/v9"
)

// fakeGameDatabase holds the suite row of each account. gamedata has the tests of
// the statements that delete the real ones.
type fakeGameDatabase struct {
	rows                map[gamedata.Account]bool
	beginErr, commitErr error
	open                int
}

type fakeGameDataDeletion struct {
	db       *fakeGameDatabase
	accounts []gamedata.Account
	suite    int64
	done     bool
}

func (d *fakeGameDataDeletion) Removed() (suite, mysekai int64) { return d.suite, 0 }

func (d *fakeGameDataDeletion) Commit(context.Context) error {
	if d.db.commitErr != nil {
		return d.db.commitErr
	}
	for _, account := range d.accounts {
		delete(d.db.rows, account)
	}
	d.Rollback(context.Background())
	return nil
}

func (d *fakeGameDataDeletion) Rollback(context.Context) {
	if !d.done {
		d.done = true
		d.db.open--
	}
}

func useFakeGameDatabase(t *testing.T, accounts ...gamedata.Account) *fakeGameDatabase {
	t.Helper()
	db := &fakeGameDatabase{rows: map[gamedata.Account]bool{}}
	for _, account := range accounts {
		db.rows[account] = true
	}
	previous := beginGameDataDeletion
	t.Cleanup(func() { beginGameDataDeletion = previous })
	beginGameDataDeletion = func(_ context.Context, _ *gamedata.Service, accounts []gamedata.Account) (gameDataDeletion, error) {
		if db.beginErr != nil {
			return nil, db.beginErr
		}
		d := &fakeGameDataDeletion{db: db, accounts: accounts}
		for _, account := range accounts {
			if db.rows[account] {
				d.suite++
			}
		}
		db.open++
		return d, nil
	}
	return db
}

func (db *fakeGameDatabase) left() []string {
	left := []string{}
	for account := range maps.Keys(db.rows) {
		left = append(left, account.Server+":"+strconv.FormatInt(account.UserID, 10))
	}
	slices.Sort(left)
	return left
}

type deletionFixture struct {
	helper *harukiAPIHelper.HarukiToolboxRouterHelpers
	redis  *harukiRedis.HarukiRedisManager
	db     *postgresql.Client
	game   *fakeGameDatabase
	app    *fiber.App
}

// newDeletionFixture has the user "target", whose verified accounts are jp:1 and
// en:2, among everything that comes near to being theirs.
func newDeletionFixture(t *testing.T) *deletionFixture {
	t.Helper()
	helper, manager, ctx := newAdminUserIntegrationSessionHelper(t)
	helper.DBManager.DB = newAdminUserTicketNotificationTestHelper(t).DBManager.DB
	db := helper.DBManager.DB
	for _, id := range []string{"target", "other"} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").ExecX(ctx)
	}
	db.User.Create().SetID("actor").SetName("actor").SetEmail("actor@example.test").SetRole(user.RoleSuperAdmin).ExecX(ctx)
	bind := func(server, id, owner string, verified bool) {
		db.GameAccountBinding.Create().SetServer(server).SetGameUserID(id).SetUserID(owner).SetVerified(verified).ExecX(ctx)
	}
	bind("jp", "1", "target", true)
	bind("en", "2", "target", true)
	bind("jp", "3", "target", false) // a claim that nobody checked
	bind("jp", "04", "target", true) // not the spelling uploads are stored under
	bind("jp", "4", "other", true)
	bind("en", "1", "other", true) // the same ID on another server
	bind("jp", "2", "other", true)
	bind("tw", "6", "target", true) // nothing stored
	account := func(server string, id int64) gamedata.Account { return gamedata.Account{Server: server, UserID: id} }
	game := useFakeGameDatabase(t,
		account("jp", 1), account("en", 2), account("jp", 3), account("jp", 4), account("en", 1), account("jp", 2), account("cn", 1), account("jp", 5))
	for account := range game.rows {
		for _, dataType := range []string{"suite", "mysekai"} {
			key := harukiRedis.BuildVersionedGameDataCacheKey("private", account.Server, dataType, account.UserID, "", 1)
			if err := manager.SetGameDataBodyCache(ctx, account.Server, dataType, account.UserID, key, "body", time.Hour); err != nil {
				t.Fatal(err)
			}
		}
	}

	open := func(id, creator string, messages ...string) {
		row := db.Ticket.Create().SetTicketID(id).SetCreatorUserID(creator).SetSubject(id).SetAssigneeAdminID("target").SaveX(ctx)
		for _, sender := range messages {
			db.TicketMessage.Create().SetTicketID(row.ID).SetSenderUserID(sender).SetMessage(id + " " + sender).ExecX(ctx)
		}
	}
	open("own-1", "target", "target", "actor", "target")
	open("own-2", "target", "target")
	open("others", "other", "other", "target")
	db.UploadLog.Create().SetServer("jp").SetGameUserID("1").SetToolboxUserID("target").SetDataType("suite").SetUploadMethod("manual").SetSuccess(true).SetUploadTime(time.Now()).ExecX(ctx)
	db.SystemLog.Create().SetActorType("user").SetActorUserID("target").SetAction("user.profile.update").SetResult("success").ExecX(ctx)

	app := fiber.New()
	app.Use(func(c fiber.Ctx) error {
		c.Locals("userID", "actor")
		c.Locals("userRole", roleSuperAdmin)
		return c.Next()
	})
	RegisterAdminUserRoutes(helper, app.Group("/api/admin"), nil, harukiAPIHelper.UserDataBuilder{}, func(c fiber.Ctx) error { return c.Next() }, "")
	return &deletionFixture{helper: helper, redis: manager, db: db, game: game, app: app}
}

type deletionAnswer struct {
	Deleted bool            `json:"deleted"`
	Removed removedUserData `json:"removed"`
}

func (f *deletionFixture) request(t *testing.T, method, path, body string) (int, deletionAnswer) {
	t.Helper()
	req := httptest.NewRequest(method, "/api/admin/users/"+path, strings.NewReader(body))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	resp, err := f.app.Test(req, fiber.TestConfig{Timeout: 20 * time.Second})
	if err != nil {
		t.Error(err)
		return 0, deletionAnswer{}
	}
	defer func() { _ = resp.Body.Close() }()
	var answer harukiAPIHelper.GenericResponse[deletionAnswer]
	if err := json.UnmarshalRead(resp.Body, &answer); err != nil && resp.StatusCode == http.StatusOK && method == http.MethodDelete {
		t.Error(err)
	}
	if answer.UpdatedData == nil {
		return resp.StatusCode, deletionAnswer{}
	}
	return resp.StatusCode, *answer.UpdatedData
}

func (f *deletionFixture) delete(t *testing.T) (int, deletionAnswer) {
	t.Helper()
	return f.request(t, http.MethodDelete, "target/permanent", `{"confirmUserId":"target"}`)
}

// cached lists the accounts of which the caches still hold a body.
func (f *deletionFixture) cached(t *testing.T) []string {
	t.Helper()
	cached := []string{}
	for _, key := range f.redis.Redis.Keys(t.Context(), harukiRedis.GameDataNamespace()+":private:*").Val() {
		parts := strings.Split(key, ":")
		cached = append(cached, parts[2]+":"+parts[4])
	}
	slices.Sort(cached)
	return slices.Compact(cached)
}

func (f *deletionFixture) audited(t *testing.T, result string) []map[string]any {
	t.Helper()
	var metadata []map[string]any
	for _, row := range f.db.SystemLog.Query().Where(systemlog.ActionEQ(adminAuditActionUserDelete), systemlog.ResultEQ(systemlog.Result(result))).Order(systemlog.ByID()).AllX(t.Context()) {
		metadata = append(metadata, row.Metadata)
	}
	return metadata
}

var (
	allStoredAccounts  = []string{"cn:1", "en:1", "en:2", "jp:1", "jp:2", "jp:3", "jp:4", "jp:5"}
	keptStoredAccounts = []string{"cn:1", "en:1", "jp:2", "jp:3", "jp:4", "jp:5"}
	wantRemoved        = removedUserData{GameAccounts: 3, SuiteRecords: 2, Tickets: 2, TicketMessages: 4}
)

func (f *deletionFixture) checkDeleted(t *testing.T) {
	t.Helper()
	ctx := t.Context()
	if left := f.game.left(); !slices.Equal(left, keptStoredAccounts) || f.game.open != 0 {
		t.Errorf("game data left = %v, open transactions %d", left, f.game.open)
	}
	// Every binding that goes clears the cached answers about its account.
	if cached := f.cached(t); !slices.Equal(cached, []string{"cn:1", "en:1", "jp:2", "jp:5"}) {
		t.Errorf("caches left = %v", cached)
	}
	if tickets := f.db.Ticket.Query().Order(ticket.ByID()).AllX(ctx); len(tickets) != 1 || tickets[0].TicketID != "others" {
		t.Errorf("tickets left = %v", tickets)
	}
	if messages := f.db.TicketMessage.Query().Order(ticketmessage.ByID()).Select(ticketmessage.FieldMessage).StringsX(ctx); !slices.Equal(messages, []string{"others other", "others target"}) {
		t.Errorf("messages left = %v", messages)
	}
	if n := f.db.GameAccountBinding.Query().Where(gameaccountbinding.HasUserWith(user.IDEQ("other"))).CountX(ctx); n != 3 {
		t.Errorf("%d bindings of the other user are left", n)
	}
	if f.db.UploadLog.Query().CountX(ctx) != 1 || !f.db.SystemLog.Query().Where(systemlog.ActorUserIDEQ("target")).ExistX(ctx) {
		t.Error("the upload or audit history went with the account")
	}
	if f.db.User.Query().Where(user.IDEQ("target")).ExistX(ctx) {
		t.Error("the account is still there")
	}
}

func TestDeletionRemovesOnlyWhatBelongsToTheUser(t *testing.T) {
	f := newDeletionFixture(t)
	status, answer := f.delete(t)
	if status != http.StatusOK || !answer.Deleted || answer.Removed != wantRemoved {
		t.Fatalf("status %d, answer %+v", status, answer)
	}
	f.checkDeleted(t)
	audited := f.audited(t, "success")
	if len(audited) != 1 {
		t.Fatalf("audit entries = %v", audited)
	}
	if removed, _ := audited[0]["removed"].(map[string]any); removed["suiteRecords"] != float64(2) || removed["tickets"] != float64(2) || removed["ticketMessages"] != float64(4) || removed["gameAccounts"] != float64(3) {
		t.Fatalf("audit entry = %v", audited[0])
	}
	for account, want := range map[gamedata.Account]bool{{Server: "jp", UserID: 1}: true, {Server: "en", UserID: 2}: true, {Server: "en", UserID: 1}: false, {Server: "jp", UserID: 3}: false, {Server: "jp", UserID: 4}: false} {
		if marked, err := f.redis.GameDataDeletedLately(t.Context(), account.Server, account.UserID); err != nil || marked != want {
			t.Errorf("uploads of %v refused = %v, %v; want %v", account, marked, err, want)
		}
	}
}

type failingPipeline struct{ fail *bool }

func (h failingPipeline) DialHook(next goredis.DialHook) goredis.DialHook          { return next }
func (h failingPipeline) ProcessHook(next goredis.ProcessHook) goredis.ProcessHook { return next }
func (h failingPipeline) ProcessPipelineHook(next goredis.ProcessPipelineHook) goredis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []goredis.Cmder) error {
		if *h.fail {
			return errors.New("injected redis outage")
		}
		return next(ctx, cmds)
	}
}

// Wherever a deletion stops, the account is still there with its bindings and
// tickets, and doing it again finishes the job.
func TestInterruptedDeletionIsFinishedByRepeatingIt(t *testing.T) {
	for _, tc := range []struct {
		name     string
		gameGone bool
	}{
		{"game database unreachable", false},
		{"identity provider down", false},
		{"game database commit", false},
		{"caches", true},
		{"account commit", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeletionFixture(t)
			ctx := t.Context()
			identityStatus := http.StatusNoContent
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(identityStatus) }))
			t.Cleanup(server.Close)
			f.helper.SessionHandler.KratosAdminURL = server.URL
			f.db.User.UpdateOneID("target").SetKratosIdentityID("identity-target").ExecX(ctx)

			failure, noCaches, noCommit := errors.New("injected failure"), false, false
			f.redis.Redis.AddHook(failingPipeline{&noCaches})
			f.db.User.Use(func(next ent.Mutator) ent.Mutator {
				return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
					if noCommit && m.Op().Is(ent.OpDeleteOne) {
						tx, err := m.(interface {
							Tx() (*postgresql.Tx, error)
						}).Tx()
						if err != nil {
							return nil, err
						}
						tx.OnCommit(func(postgresql.Committer) postgresql.Committer {
							return postgresql.CommitFunc(func(context.Context, *postgresql.Tx) error { return failure })
						})
					}
					return next.Mutate(ctx, m)
				})
			})
			switch tc.name {
			case "game database unreachable":
				f.game.beginErr = failure
			case "identity provider down":
				identityStatus = http.StatusServiceUnavailable
			case "game database commit":
				f.game.commitErr = failure
			case "caches":
				noCaches = true
			case "account commit":
				noCommit = true
			}

			if status, answer := f.delete(t); status < 500 || answer.Deleted {
				t.Fatalf("status %d, answer %+v", status, answer)
			}
			if f.db.User.GetX(ctx, "target").Banned || f.db.GameAccountBinding.Query().CountX(ctx) != 8 || f.db.Ticket.Query().CountX(ctx) != 3 || f.db.TicketMessage.Query().CountX(ctx) != 6 {
				t.Fatal("the failed deletion changed the account")
			}
			want := allStoredAccounts
			if tc.gameGone {
				want = keptStoredAccounts
			}
			if left := f.game.left(); !slices.Equal(left, want) || f.game.open != 0 {
				t.Fatalf("game data left = %v, open transactions %d", left, f.game.open)
			}
			failed := f.audited(t, "failure")
			if len(failed) != 1 || (failed[0]["removed"] != nil) != tc.gameGone {
				t.Fatalf("audit entries = %v", failed)
			}

			f.game.beginErr, f.game.commitErr, identityStatus, noCaches, noCommit = nil, nil, http.StatusNotFound, false, false
			status, answer := f.delete(t)
			if status != http.StatusOK || !answer.Deleted || answer.Removed.Tickets != 2 || (answer.Removed.SuiteRecords == 0) != tc.gameGone {
				t.Fatalf("repeated: status %d, answer %+v", status, answer)
			}
			f.checkDeleted(t)
		})
	}
}

// The deletion waits for whoever holds a game account, and then deletes what is
// bound to the user by then.
func TestDeletionKeepsTheDataOfAnAccountThatMovedAway(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*testing.T, *deletionFixture)
		status int
		left   []string
	}{
		{"moved to somebody else", func(t *testing.T, f *deletionFixture) {
			f.db.GameAccountBinding.Update().Where(gameaccountbinding.ServerEQ("jp"), gameaccountbinding.GameUserIDEQ("1")).SetUserID("other").ExecX(t.Context())
		}, http.StatusOK, []string{"cn:1", "en:1", "jp:1", "jp:2", "jp:3", "jp:4", "jp:5"}},
		{"unbound", func(t *testing.T, f *deletionFixture) {
			f.db.GameAccountBinding.Delete().Where(gameaccountbinding.ServerEQ("jp"), gameaccountbinding.GameUserIDEQ("1")).ExecX(t.Context())
		}, http.StatusOK, []string{"cn:1", "en:1", "jp:1", "jp:2", "jp:3", "jp:4", "jp:5"}},
		{"another account came", func(t *testing.T, f *deletionFixture) {
			f.db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("5").SetVerified(true).SetUserID("target").ExecX(t.Context())
		}, http.StatusConflict, allStoredAccounts},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDeletionFixture(t)
			release, err := f.db.LockGameAccountMutation(t.Context(), "jp", "1")
			if err != nil {
				t.Fatal(err)
			}
			defer release()
			status := make(chan int, 1)
			go func() {
				got, _ := f.delete(t)
				status <- got
			}()
			select {
			case got := <-status:
				t.Fatalf("the deletion did not wait: %d", got)
			case <-time.After(300 * time.Millisecond):
			}
			tc.change(t, f)
			release()
			if got := <-status; got != tc.status {
				t.Fatalf("status = %d, want %d", got, tc.status)
			}
			if left := f.game.left(); !slices.Equal(left, tc.left) {
				t.Fatalf("game data left = %v, want %v", left, tc.left)
			}
		})
	}
}

// Only the permanent deletion deletes data.
func TestBanUnbindingAndTransferKeepGameDataAndTickets(t *testing.T) {
	f := newDeletionFixture(t)
	for _, step := range []struct{ method, path, body string }{
		{http.MethodPut, "target/ban", `{"reason":"fixture"}`},
		{http.MethodPut, "target/unban", `{}`},
		{http.MethodDelete, "target/game-account-bindings/en/2", `{}`},
	} {
		if status, _ := f.request(t, step.method, step.path, step.body); status != http.StatusOK {
			t.Fatalf("%s %s = %d", step.method, step.path, status)
		}
	}
	if err := transferFixtureBinding(t, f, "jp", "1", "other"); err != nil {
		t.Fatal(err)
	}
	if left := f.game.left(); !slices.Equal(left, allStoredAccounts) {
		t.Fatalf("game data left = %v", left)
	}
	if n := f.db.Ticket.Query().CountX(t.Context()); n != 3 {
		t.Fatalf("%d tickets left", n)
	}
}

func transferFixtureBinding(t *testing.T, f *deletionFixture, server, id, to string) error {
	t.Helper()
	reservation, err := gamebindings.Reserve(t.Context(), f.helper.DBManager, server, id, "target", to)
	if err != nil {
		return err
	}
	defer reservation.Release()
	binding, err := reservation.Binding(t.Context())
	if err != nil {
		return err
	}
	return reservation.Transfer(t.Context(), binding, to)
}
