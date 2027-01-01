package usergamebindings

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	harukiSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/ent/toolbox/schema"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/gamebindings"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/gameaccountbinding"

	"entgo.io/ent"
	"github.com/gofiber/fiber/v3"
	_ "github.com/mattn/go-sqlite3"
)

func TestBindingMutationsTreatForeignAndMissingAccountsTheSame(t *testing.T) {
	helper, db, ctx := newDefaultBindingTestHelper(t, "binding-mutation-scope")
	createDefaultBindingTestUser(t, db, ctx, "actor")
	createDefaultBindingTestUser(t, db, ctx, "owner")
	createBindingViaSave(t, helper, ctx, "jp", "111", "owner")
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "actor"); return c.Next() })
	app.Put("/:server/:game_user_id", handleUpdateGameAccountBinding(helper))
	app.Delete("/:server/:game_user_id", handleDeleteGameAccountBinding(helper))
	app.Put("/:server/:game_user_id/grants/:data_type/:grantee_user_id", handleUpsertGameAccountDataGrant(helper))
	for _, tc := range []struct{ method, suffix, body string }{
		{http.MethodPut, "", `{}`},
		{http.MethodDelete, "", ""},
		{http.MethodPut, "/grants/profile/owner", `{"expiresAt":"` + time.Now().UTC().Add(time.Hour).Format(time.RFC3339) + `"}`},
	} {
		var responses []string
		for _, id := range []string{"999", "000111"} {
			req := httptest.NewRequest(tc.method, "/jp/"+id+tc.suffix, strings.NewReader(tc.body))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != http.StatusNotFound {
				t.Fatalf("%s %s%s: status %d, body %q, err %v", tc.method, id, tc.suffix, resp.StatusCode, body, err)
			}
			responses = append(responses, string(body))
		}
		if responses[0] != responses[1] {
			t.Fatalf("%s %s distinguishes foreign and missing bindings", tc.method, tc.suffix)
		}
	}
	if db.GameAccountBinding.Query().CountX(ctx) != 1 || db.GameAccountDataGrant.Query().CountX(ctx) != 0 {
		t.Fatal("denied request changed bindings or grants")
	}
}

func newDefaultBindingTestHelper(t *testing.T, dbName string) (*harukiAPIHelper.HarukiToolboxRouterHelpers, *postgresql.Client, context.Context) {
	t.Helper()
	client := enttest.Open(t, "sqlite3", "file:"+dbName+"?mode=memory&cache=shared&_fk=1")
	t.Cleanup(func() {
		_ = client.Close()
	})
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{
		DBManager: &database.HarukiToolboxDBManager{DB: client},
	}
	return helper, client, context.Background()
}

func TestDefaultBindingUpdateRollsBackWhenTargetIsNoLongerVerified(t *testing.T) {
	helper, db, ctx := newDefaultBindingTestHelper(t, "binding-default-guard")
	createDefaultBindingTestUser(t, db, ctx, "owner")
	createBindingViaSave(t, helper, ctx, "jp", "111", "owner")
	createBindingViaSave(t, helper, ctx, "jp", "222", "owner")
	targetID := db.GameAccountBinding.Query().Where(gameaccountbinding.GameUserIDEQ("222")).OnlyIDX(ctx)
	db.GameAccountBinding.Use(func(next ent.Mutator) ent.Mutator {
		return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
			binding := mutation.(*postgresql.GameAccountBindingMutation)
			if value, ok := binding.IsDefault(); binding.Op().Is(ent.OpUpdateOne) && ok && value {
				if err := binding.Client().GameAccountBinding.Update().Where(gameaccountbinding.IDEQ(targetID)).SetVerified(false).Exec(ctx); err != nil {
					return nil, err
				}
			}
			return next.Mutate(ctx, mutation)
		})
	})
	app := fiber.New()
	app.Put("/:server/:game_user_id", func(c fiber.Ctx) error {
		c.Locals("userID", "owner")
		return c.Next()
	}, handleUpdateGameAccountBinding(helper))
	req := httptest.NewRequest(http.MethodPut, "/jp/222", strings.NewReader(`{"suite":{},"mysekai":{},"isDefault":true}`))
	req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
	response, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", response.StatusCode)
	}
	if !queryBindingIsDefault(t, db, ctx, "jp", "111") || queryBindingIsDefault(t, db, ctx, "jp", "222") {
		t.Fatal("the rejected update changed the user's default binding")
	}
}

// Two requests of one user name different game accounts, so only the user's own
// lock keeps them from both leaving a default behind. Turning sharing off and
// unbinding cannot do that and must work while the user's lock is taken.
func TestOnlyDefaultChangesWaitForTheUsersOtherChanges(t *testing.T) {
	helper, db, ctx := newDefaultBindingTestHelper(t, t.Name())
	createDefaultBindingTestUser(t, db, ctx, "owner")
	for _, id := range []string{"111", "222"} {
		createBindingViaSave(t, helper, ctx, "jp", id, "owner")
	}
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "owner"); return c.Next() })
	app.Put("/:server/:game_user_id", handleCreateGameAccountBinding(helper))
	app.Patch("/:server/:game_user_id", handleUpdateGameAccountBinding(helper))
	app.Delete("/:server/:game_user_id", handleDeleteGameAccountBinding(helper))
	for _, tc := range []struct {
		method, body string
		waits        bool
	}{
		{http.MethodPatch, `{"suite":null}`, false},
		{http.MethodPut, `{"suite":null}`, false},
		{http.MethodPatch, `{"isDefault":true}`, true},
		{http.MethodDelete, ``, false},
	} {
		release, err := db.LockUserMutations(ctx, "owner")
		if err != nil {
			t.Fatal(err)
		}
		status := make(chan int, 1)
		go func() {
			req := httptest.NewRequest(tc.method, "/jp/222", strings.NewReader(tc.body))
			req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
			resp, err := app.Test(req, fiber.TestConfig{Timeout: 10 * time.Second})
			if err != nil {
				status <- 0
				return
			}
			_ = resp.Body.Close()
			status <- resp.StatusCode
		}()
		// A request that must not wait gets the time a slow machine needs. A
		// blocked one would give up after five seconds.
		limit := 100 * time.Millisecond
		if !tc.waits {
			limit = 4 * time.Second
		}
		var got int
		early := true
		select {
		case got = <-status:
			release()
		case <-time.After(limit):
			early = false
			release()
			got = <-status
		}
		if got != http.StatusOK || early == tc.waits {
			t.Errorf("%s %s = %d, answered during the user's other change: %v", tc.method, tc.body, got, early)
		}
	}
}

func createDefaultBindingTestUser(t *testing.T, client *postgresql.Client, ctx context.Context, id string) {
	t.Helper()
	if _, err := client.User.Create().
		SetID(id).
		SetName(id).
		SetEmail(id + "@example.com").
		Save(ctx); err != nil {
		t.Fatalf("create user %s returned error: %v", id, err)
	}
}

func reserveAndSave(t *testing.T, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, existing *postgresql.GameAccountBinding, server, gameUserID, userID string, req harukiAPIHelper.CreateGameAccountBindingPayload) (*gameAccountBindingSaveResult, error) {
	t.Helper()
	reservation, err := gamebindings.Reserve(t.Context(), helper.DBManager, server, gameUserID, userID, bindingOwnerID(existing))
	if err != nil {
		t.Fatal(err)
	}
	defer reservation.Release()
	return saveGameAccountBinding(t.Context(), reservation, existing, userID, req)
}

func createBindingViaSave(t *testing.T, helper *harukiAPIHelper.HarukiToolboxRouterHelpers, ctx context.Context, server, gameUserID, owner string) {
	t.Helper()
	if _, err := reserveAndSave(t, helper, nil, server, gameUserID, owner, harukiAPIHelper.CreateGameAccountBindingPayload{
		Suite:   harukiAPIHelper.SubmitSwitches(harukiSchema.SuiteDataPrivacySettings{}),
		MySekai: harukiAPIHelper.SubmitSwitches(harukiSchema.MysekaiDataPrivacySettings{}),
	}); err != nil {
		t.Fatalf("saveGameAccountBinding(%s/%s) returned error: %v", server, gameUserID, err)
	}
}

func queryBindingIsDefault(t *testing.T, client *postgresql.Client, ctx context.Context, server, gameUserID string) bool {
	t.Helper()
	binding, err := client.GameAccountBinding.Query().
		Where(
			gameaccountbinding.ServerEQ(server),
			gameaccountbinding.GameUserIDEQ(gameUserID),
		).
		Only(ctx)
	if err != nil {
		t.Fatalf("query binding %s/%s returned error: %v", server, gameUserID, err)
	}
	return binding.IsDefault
}

func TestFirstBindingBecomesDefaultAndLaterOnesDoNot(t *testing.T) {
	helper, client, ctx := newDefaultBindingTestHelper(t, "binding-default-first")
	createDefaultBindingTestUser(t, client, ctx, "owner")

	createBindingViaSave(t, helper, ctx, "jp", "111", "owner")
	createBindingViaSave(t, helper, ctx, "cn", "222", "owner")

	if !queryBindingIsDefault(t, client, ctx, "jp", "111") {
		t.Fatalf("first binding should become the default")
	}
	if queryBindingIsDefault(t, client, ctx, "cn", "222") {
		t.Fatalf("second binding must not steal the default")
	}
}

func TestTransferredBindingDropsPreviousOwnersDefaultFlag(t *testing.T) {
	helper, client, ctx := newDefaultBindingTestHelper(t, "binding-default-transfer")
	createDefaultBindingTestUser(t, client, ctx, "old-owner")
	createDefaultBindingTestUser(t, client, ctx, "new-owner")

	// old-owner's first (and default) binding; new-owner already has a default.
	createBindingViaSave(t, helper, ctx, "jp", "111", "old-owner")
	createBindingViaSave(t, helper, ctx, "jp", "999", "new-owner")

	existing, err := client.GameAccountBinding.Query().
		Where(gameaccountbinding.GameUserIDEQ("111")).
		WithUser().
		Only(ctx)
	if err != nil {
		t.Fatalf("query existing binding returned error: %v", err)
	}
	if _, err := reserveAndSave(t, helper, existing, "jp", "111", "new-owner", harukiAPIHelper.CreateGameAccountBindingPayload{
		Suite:   harukiAPIHelper.SubmitSwitches(harukiSchema.SuiteDataPrivacySettings{}),
		MySekai: harukiAPIHelper.SubmitSwitches(harukiSchema.MysekaiDataPrivacySettings{}),
	}); err != nil {
		t.Fatalf("transfer saveGameAccountBinding returned error: %v", err)
	}

	if queryBindingIsDefault(t, client, ctx, "jp", "111") {
		t.Fatalf("transferred binding must not keep the previous owner's default flag")
	}
	if !queryBindingIsDefault(t, client, ctx, "jp", "999") {
		t.Fatalf("new owner's existing default must survive the transfer")
	}
}

func TestTransferredBindingBecomesDefaultWhenNewOwnerHasNone(t *testing.T) {
	helper, client, ctx := newDefaultBindingTestHelper(t, "binding-default-transfer-empty")
	createDefaultBindingTestUser(t, client, ctx, "old-owner")
	createDefaultBindingTestUser(t, client, ctx, "new-owner")

	createBindingViaSave(t, helper, ctx, "jp", "111", "old-owner")

	existing, err := client.GameAccountBinding.Query().
		Where(gameaccountbinding.GameUserIDEQ("111")).
		WithUser().
		Only(ctx)
	if err != nil {
		t.Fatalf("query existing binding returned error: %v", err)
	}
	if _, err := reserveAndSave(t, helper, existing, "jp", "111", "new-owner", harukiAPIHelper.CreateGameAccountBindingPayload{
		Suite:   harukiAPIHelper.SubmitSwitches(harukiSchema.SuiteDataPrivacySettings{}),
		MySekai: harukiAPIHelper.SubmitSwitches(harukiSchema.MysekaiDataPrivacySettings{}),
	}); err != nil {
		t.Fatalf("transfer saveGameAccountBinding returned error: %v", err)
	}

	if !queryBindingIsDefault(t, client, ctx, "jp", "111") {
		t.Fatalf("binding transferred to an owner without a default should become their default")
	}
}

func TestUnlinkAndRebindNeverRestoresOldGrants(t *testing.T) {
	helper, db, ctx := newDefaultBindingTestHelper(t, "binding-grant-lifecycle")
	for _, id := range []string{"owner", "delegate"} {
		createDefaultBindingTestUser(t, db, ctx, id)
	}
	createBindingViaSave(t, helper, ctx, "jp", "123", "owner")
	giveGrant := func() {
		t.Helper()
		if _, err := db.UpsertGameAccountDataGrant(ctx, "owner", "delegate", "jp", "123", "suite", time.Now().Add(time.Hour), []string{"read", "write"}); err != nil {
			t.Fatal(err)
		}
	}
	giveGrant()
	app := fiber.New()
	app.Delete("/:server/:game_user_id", func(c fiber.Ctx) error {
		c.Locals("userID", "owner")
		return c.Next()
	}, handleDeleteGameAccountBinding(helper))
	resp, err := app.Test(httptest.NewRequest(http.MethodDelete, "/jp/123", nil))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || db.GameAccountDataGrant.Query().CountX(ctx) != 0 {
		t.Fatalf("unlink status=%d, remaining grants=%d", resp.StatusCode, db.GameAccountDataGrant.Query().CountX(ctx))
	}
	// Seed an orphan left by an older version directly. Normal writes now
	// reject an absent binding at the persistence boundary.
	db.GameAccountDataGrant.Create().SetOwnerUserID("owner").SetGranteeUserID("delegate").
		SetServer("jp").SetGameUserID("123").SetDataType("suite").
		SetCanRead(true).SetCanWrite(true).SetExpiresAt(time.Now().Add(time.Hour)).ExecX(ctx)
	createBindingViaSave(t, helper, ctx, "jp", "123", "owner")
	access, err := db.CanWriteGameAccountData(ctx, "delegate", "jp", "123", "suite", time.Now())
	if err != nil || access.Allowed || db.GameAccountDataGrant.Query().CountX(ctx) != 0 {
		t.Fatalf("old grant survived recreation: %+v, %v", access, err)
	}
}

func TestBindingPrivacyAndDeleteDoNotCommitAfterOwnershipChanged(t *testing.T) {
	for _, method := range []string{http.MethodPut, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			helper, db, ctx := newDefaultBindingTestHelper(t, "binding-write-ownership-"+method)
			createDefaultBindingTestUser(t, db, ctx, "owner")
			createDefaultBindingTestUser(t, db, ctx, "new-owner")
			createBindingViaSave(t, helper, ctx, "jp", "42", "owner")
			binding := db.GameAccountBinding.Query().OnlyX(ctx)
			db.GameAccountBinding.Use(func(next ent.Mutator) ent.Mutator {
				return ent.MutateFunc(func(ctx context.Context, mutation ent.Mutation) (ent.Value, error) {
					op := mutation.Op()
					if op.Is(ent.OpUpdateOne | ent.OpDeleteOne) {
						writer := mutation.(*postgresql.GameAccountBindingMutation).Client()
						if err := writer.GameAccountBinding.Update().Where(gameaccountbinding.IDEQ(binding.ID)).SetUserID("new-owner").Exec(ctx); err != nil {
							return nil, err
						}
					}
					return next.Mutate(ctx, mutation)
				})
			})
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error { c.Locals("userID", "owner"); return c.Next() })
			app.Put("/:server/:game_user_id", handleUpdateGameAccountBinding(helper))
			app.Delete("/:server/:game_user_id", handleDeleteGameAccountBinding(helper))
			body := `{"suite":{},"mysekai":{}}`
			for _, tc := range []struct {
				path   string
				status int
			}{
				{"/jp/not-numeric", http.StatusBadRequest},
				{"/jp/00042", http.StatusNotFound},
			} {
				req := httptest.NewRequest(method, tc.path, strings.NewReader(body))
				req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
				response, err := app.Test(req)
				if err != nil {
					t.Fatal(err)
				}
				_ = response.Body.Close()
				if response.StatusCode != tc.status {
					t.Fatalf("%s %s returned %d, want %d", method, tc.path, response.StatusCode, tc.status)
				}
			}
			if _, err := db.GameAccountBinding.Get(ctx, binding.ID); err != nil {
				t.Fatalf("stale owner removed the binding: %v", err)
			}
		})
	}
}

func TestGrantRouteRejectsUnverifiedAndBannedParticipantsWithoutWriting(t *testing.T) {
	helper, db, ctx := newDefaultBindingTestHelper(t, "grant-write-denials")
	for _, id := range []string{"owner", "delegate"} {
		createDefaultBindingTestUser(t, db, ctx, id)
	}
	binding := db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("42").SetUserID("owner").SaveX(ctx)
	app := fiber.New()
	app.Put("/:server/:game_user_id/:data_type/:grantee_user_id", func(c fiber.Ctx) error {
		c.Locals("userID", c.Get("Test-Actor"))
		return c.Next()
	}, handleUpsertGameAccountDataGrant(helper))
	request := func(actor, grantee string, want int, message string) {
		t.Helper()
		body := `{"expiresAt":"` + time.Now().UTC().Add(time.Hour).Format(time.RFC3339) + `"}`
		req := httptest.NewRequest(http.MethodPut, "/jp/42/suite/"+grantee, strings.NewReader(body))
		req.Header.Set(fiber.HeaderContentType, fiber.MIMEApplicationJSON)
		req.Header.Set("Test-Actor", actor)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want || !strings.Contains(string(raw), message) || db.GameAccountDataGrant.Query().CountX(ctx) != 0 {
			t.Fatalf("grant denial returned %d %s, want %d %s, or wrote a grant", resp.StatusCode, raw, want, message)
		}
	}
	createDefaultBindingTestUser(t, db, ctx, "banned")
	db.User.UpdateOneID("banned").SetBanned(true).ExecX(ctx)
	// Without a verified account to share, the answer does not depend on the grantee.
	for _, grantee := range []string{"delegate", "missing", "banned"} {
		request("owner", grantee, http.StatusBadRequest, "binding is not verified yet")
	}
	for _, grantee := range []string{"owner", "missing", "banned"} {
		request("delegate", grantee, http.StatusNotFound, "binding not found")
	}
	request("missing", "delegate", http.StatusUnauthorized, "invalid user session")
	db.GameAccountBinding.UpdateOneID(binding.ID).SetVerified(true).ExecX(ctx)
	request("owner", "missing", http.StatusNotFound, "grantee user not found")
	request("owner", "banned", http.StatusNotFound, "grantee user not found")
	db.User.UpdateOneID("owner").SetBanned(true).ExecX(ctx)
	request("owner", "delegate", http.StatusForbidden, "account is banned")
}
