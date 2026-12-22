package adminusers

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	json "encoding/json/v2"
	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/oauth2"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/systemlog"
	userSchema "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/user"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"entgo.io/ent"
	"github.com/gofiber/fiber/v3"
	goredis "github.com/redis/go-redis/v9"
)

type deletionRedisFailure struct{ command string }

func (h deletionRedisFailure) DialHook(next goredis.DialHook) goredis.DialHook { return next }
func (h deletionRedisFailure) ProcessPipelineHook(next goredis.ProcessPipelineHook) goredis.ProcessPipelineHook {
	return next
}
func (h deletionRedisFailure) ProcessHook(next goredis.ProcessHook) goredis.ProcessHook {
	return func(ctx context.Context, cmd goredis.Cmder) error {
		if cmd.Name() == h.command {
			return errors.New("injected redis outage")
		}
		return next(ctx, cmd)
	}
}

func TestDeletionServiceFailuresRollBackAndReportFailure(t *testing.T) {
	for _, scenario := range []string{"no-redis", "redis-lock", "session", "vault", "oauth", "database-update", "database-delete"} {
		t.Run(scenario, func(t *testing.T) {
			helper, manager, ctx := newAdminUserIntegrationSessionHelper(t)
			helper.DBManager.DB = newAdminUserTicketNotificationTestHelper(t).DBManager.DB
			db := helper.DBManager.DB
			db.User.Create().SetID("target").SetName("Target").SetEmail("target@example.test").SaveX(ctx)
			db.SocialPlatformInfo.Create().SetPlatform("qq").SetPlatformUserID("123456789").SetUserID("target").SaveX(ctx)
			var hydra *oauth2.HydraConfig
			wantStatus := http.StatusServiceUnavailable
			switch scenario {
			case "no-redis":
				helper.DBManager.Redis = nil
			case "redis-lock":
				manager.Redis.AddHook(deletionRedisFailure{command: "set"})
			case "session":
				manager.Redis.AddHook(deletionRedisFailure{command: "scan"})
			case "vault":
				manager.Redis.AddHook(deletionRedisFailure{command: "smembers"})
			case "oauth":
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) }))
				t.Cleanup(server.Close)
				hydra = oauth2.NewHydraConfig(oauth2.HydraConfigOptions{Provider: oauth2.ProviderHydra, AdminURL: server.URL, RequestTimeout: time.Second})
			case "database-update", "database-delete":
				wantStatus = http.StatusInternalServerError
				op := ent.OpUpdate
				if scenario == "database-delete" {
					op = ent.OpDeleteOne
				}
				db.User.Use(func(next ent.Mutator) ent.Mutator {
					return ent.MutateFunc(func(ctx context.Context, m ent.Mutation) (ent.Value, error) {
						if m.Op().Is(op) {
							return nil, errors.New("injected database failure")
						}
						return next.Mutate(ctx, m)
					})
				})
			}
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error {
				c.Locals("userID", "actor")
				c.Locals("userRole", roleSuperAdmin)
				return c.Next()
			})
			app.Delete("/users/:target_user_id/permanent", handleDeleteUser(helper, hydra, ""))
			req := httptest.NewRequest(http.MethodDelete, "/users/target/permanent", strings.NewReader(`{"confirmUserId":"target"}`))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != wantStatus {
				raw, _ := io.ReadAll(resp.Body)
				t.Fatalf("status=%d body=%s", resp.StatusCode, raw)
			}
			if db.User.GetX(ctx, "target").Banned || db.SocialPlatformInfo.Query().CountX(ctx) != 1 {
				t.Fatal("failed deletion changed account or binding")
			}
			if !db.SystemLog.Query().Where(systemlog.ActionEQ(adminAuditActionUserDelete), systemlog.ResultEQ("failure")).ExistX(ctx) {
				t.Fatal("missing failure audit")
			}
		})
	}
}

func TestPermanentDeletionRouteReturnsAcknowledgementAndAudit(t *testing.T) {
	helper, _, ctx := newAdminUserIntegrationSessionHelper(t)
	helper.DBManager.DB = newAdminUserTicketNotificationTestHelper(t).DBManager.DB
	db := helper.DBManager.DB
	db.User.Create().SetID("actor").SetName("Admin").SetEmail("actor@example.test").SetRole(userSchema.RoleSuperAdmin).SaveX(ctx)
	avatarDir := t.TempDir()
	const filename = "2265ef0c-23e6-43ca-b90e-980b6dc2b4e4.png"
	file := filepath.Join(avatarDir, filename)
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	db.User.Create().SetID("target").SetName("Target").SetEmail("target@example.test").SetAvatarPath(filename).SaveX(ctx)
	db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("123").SetUserID("target").SaveX(ctx)
	app := fiber.New()
	app.Use(func(c fiber.Ctx) error { c.Locals("userID", "actor"); return c.Next() })
	RegisterAdminUserRoutes(helper, app.Group("/api/admin"), nil, harukiAPIHelper.UserDataBuilder{}, func(c fiber.Ctx) error { return c.Next() }, avatarDir)
	req := httptest.NewRequest(http.MethodDelete, "/api/admin/users/target/permanent", strings.NewReader(`{"confirmUserId":"target"}`))
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var body harukiAPIHelper.GenericResponse[struct {
		UserID  string `json:"userId"`
		Deleted bool   `json:"deleted"`
	}]
	if err := json.UnmarshalRead(resp.Body, &body); err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 200 || body.UpdatedData == nil || body.UpdatedData.UserID != "target" || !body.UpdatedData.Deleted {
		t.Fatalf("status=%d acknowledgement=%+v", resp.StatusCode, body.UpdatedData)
	}
	if _, err := os.Stat(file); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("avatar remained after successful deletion: %v", err)
	}
	if db.User.Query().Where(userSchema.IDEQ("target")).ExistX(ctx) {
		t.Fatal("acknowledged deletion retained account")
	}
	if !db.SystemLog.Query().Where(systemlog.ActionEQ(adminAuditActionUserDelete), systemlog.TargetIDEQ("target"), systemlog.ResultEQ("success")).ExistX(ctx) {
		t.Fatal("missing permanent-deletion audit")
	}
}

func TestDeletionRechecksTargetRoleAfterInitialLookup(t *testing.T) {
	helper, _, ctx := newAdminUserIntegrationSessionHelper(t)
	helper.DBManager.DB = newAdminUserTicketNotificationTestHelper(t).DBManager.DB
	db := helper.DBManager.DB
	db.User.Create().SetID("target").SetName("Target").SetEmail("target@example.test").SetRole(userSchema.RoleSuperAdmin).SaveX(ctx)
	if _, err := permanentlyDeleteUser(ctx, helper, nil, "actor", roleAdmin, "target", ""); err == nil {
		t.Fatal("ordinary admin deleted a target promoted to super-admin")
	}
	if db.User.GetX(ctx, "target").Banned {
		t.Fatal("guarded deletion changed protected user")
	}
}

func TestPermanentlyDeleteUserCleansBindingsAndIdentity(t *testing.T) {
	for _, identityStatus := range []int{http.StatusNoContent, http.StatusNotFound} {
		t.Run(http.StatusText(identityStatus), func(t *testing.T) {
			helper, manager, ctx := newAdminUserIntegrationSessionHelper(t)
			helper.DBManager.DB = newAdminUserTicketNotificationTestHelper(t).DBManager.DB
			db := helper.DBManager.DB
			for _, id := range []string{"target", "other"} {
				db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").SaveX(ctx)
			}
			db.User.UpdateOneID("target").SetKratosIdentityID("identity-target").SaveX(ctx)
			db.SocialPlatformInfo.Create().SetPlatform("qq").SetPlatformUserID("123456789").SetUserID("target").SetVerified(true).SaveX(ctx)
			db.AuthorizeSocialPlatformInfo.Create().SetPlatform("qqbot").SetPlatformUserID("qid").SetPlatformID(1).SetUserID("target").SaveX(ctx)
			db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("123").SetUserID("target").SaveX(ctx)
			db.IOSScriptCode.Create().SetUserID("target").SetUploadCode("test-code").SaveX(ctx)
			for _, pair := range [][2]string{{"target", "other"}, {"other", "target"}} {
				db.GameAccountDataGrant.Create().SetOwnerUserID(pair[0]).SetGranteeUserID(pair[1]).SetServer("jp").SetGameUserID("123").SetDataType("suite").SetExpiresAt(time.Now().Add(time.Hour)).SaveX(ctx)
			}
			db.InheritVaultKey.Create().SetUserID("target").SetKeyVersion(1).SetPublicKey([]byte("public")).SetWrappedPrivateKey([]byte("sealed")).SetWrapScheme("test").SetSecretKind("pin").SetKdfParams("{}").SetMasterKeyVersion(1).SetCreatedAt(time.Now()).SetUpdatedAt(time.Now()).SaveX(ctx)
			db.InheritVaultEntry.Create().SetID("entry").SetUserID("target").SetServer("jp").SetGameUserID(123).SetKeyVersion(1).SetWrapScheme("test").SetCredentialSealed([]byte("sealed")).SetCredentialExpiresAt(time.Now().Add(time.Hour)).SetCreatedAt(time.Now()).SetUpdatedAt(time.Now()).SaveX(ctx)
			db.Playlist.Create().SetID("playlist").SetUserID("target").SetName("fixture").SaveX(ctx)
			db.PlaylistItem.Create().SetPlaylistID("playlist").SetMusicID(1).SetRegion("jp").SetPosition(0).SaveX(ctx)
			if err := manager.Redis.Set(ctx, "target:session", "session", time.Hour).Err(); err != nil {
				t.Fatal(err)
			}
			if err := manager.Redis.Set(ctx, "other:session", "session", time.Hour).Err(); err != nil {
				t.Fatal(err)
			}
			identityCalls := 0
			revoked := map[string]bool{}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodDelete {
					t.Errorf("unexpected method %s", r.Method)
					w.WriteHeader(400)
					return
				}
				switch r.URL.Path {
				case "/admin/identities/identity-target":
					identityCalls++
					w.WriteHeader(identityStatus)
				case "/admin/oauth2/auth/sessions/consent":
					revoked[r.URL.Query().Get("subject")] = true
					w.WriteHeader(204)
				default:
					t.Errorf("unexpected provider path %s", r.URL.Path)
					w.WriteHeader(404)
				}
			}))
			t.Cleanup(server.Close)
			helper.SessionHandler.KratosAdminURL = server.URL
			hydra := oauth2.NewHydraConfig(oauth2.HydraConfigOptions{Provider: oauth2.ProviderHydra, AdminURL: server.URL, RequestTimeout: time.Second})
			bindings, err := permanentlyDeleteUser(ctx, helper, hydra, "admin", roleSuperAdmin, "target", "")
			if err != nil {
				t.Fatal(err)
			}
			if len(bindings) != 1 || identityCalls != 1 || !revoked["identity-target"] || !revoked["target"] {
				t.Fatalf("cleanup missing: bindings=%d identity=%d revoked=%v", len(bindings), identityCalls, revoked)
			}
			if db.User.Query().CountX(ctx) != 1 || db.User.GetX(ctx, "other").Banned {
				t.Fatal("wrong user deleted or changed")
			}
			counts := []int{db.SocialPlatformInfo.Query().CountX(ctx), db.AuthorizeSocialPlatformInfo.Query().CountX(ctx), db.GameAccountBinding.Query().CountX(ctx), db.GameAccountDataGrant.Query().CountX(ctx), db.IOSScriptCode.Query().CountX(ctx), db.InheritVaultEntry.Query().CountX(ctx), db.InheritVaultKey.Query().CountX(ctx), db.Playlist.Query().CountX(ctx), db.PlaylistItem.Query().CountX(ctx)}
			for _, count := range counts {
				if count != 0 {
					t.Fatalf("account dependencies retained: %v", counts)
				}
			}
			if manager.Redis.Exists(ctx, "target:session", harukiRedis.InheritActiveKeyPrefix+"target").Val() != 0 || manager.Redis.Exists(ctx, "other:session").Val() != 1 {
				t.Fatal("sessions or deletion lock not cleaned correctly")
			}
			// The old QQ can now be attached to another account.
			db.SocialPlatformInfo.Create().SetPlatform("qq").SetPlatformUserID("123456789").SetUserID("other").SaveX(ctx)
		})
	}
}

// With linked logout, the applications' logins end before the grants go: Hydra
// finds the applications to notify through the grants.
func TestDeletionEndsTheApplicationsLoginsBeforeTheirGrants(t *testing.T) {
	helper, _, ctx := newAdminUserIntegrationSessionHelper(t)
	helper.DBManager.DB = newAdminUserTicketNotificationTestHelper(t).DBManager.DB
	db := helper.DBManager.DB
	db.User.Create().SetID("target").SetName("Target").SetEmail("target@example.test").SetKratosIdentityID("identity-target").SaveX(ctx)
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls = append(calls, r.URL.Path)
		if r.URL.Path == "/admin/identities/identity-target/sessions" {
			w.WriteHeader(http.StatusNotFound) // no session is left, for example at the second attempt
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(server.Close)
	helper.SessionHandler.KratosAdminURL = server.URL
	hydra := oauth2.NewHydraConfig(oauth2.HydraConfigOptions{Provider: oauth2.ProviderHydra, AdminURL: server.URL, RequestTimeout: time.Second})
	failure := errors.New("Hydra is down")
	helper.SessionHandler.SessionsRevoked = func(_ context.Context, identityID string) error {
		calls = append(calls, "the logins of "+identityID)
		return failure
	}

	wantFirst := []string{"/admin/identities/identity-target/sessions", "the logins of identity-target"}
	var refused *fiber.Error
	if _, err := permanentlyDeleteUser(ctx, helper, hydra, "admin", roleSuperAdmin, "target", ""); !errors.As(err, &refused) || refused.Code != http.StatusServiceUnavailable {
		t.Fatalf("deletion with logins that remain: %v", err)
	}
	if !slices.Equal(calls, wantFirst) || db.User.GetX(ctx, "target").Banned {
		t.Fatalf("a deletion that failed went on or changed the user: %v", calls)
	}
	calls, failure = nil, nil
	if _, err := permanentlyDeleteUser(ctx, helper, hydra, "admin", roleSuperAdmin, "target", ""); err != nil {
		t.Fatal(err)
	}
	const grants = "/admin/oauth2/auth/sessions/consent"
	if want := append(wantFirst, grants, grants, "/admin/identities/identity-target"); !slices.Equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

func TestDeleteUserRejectsUnconfirmedAndProtectedTargets(t *testing.T) {
	for _, tc := range []struct {
		name, actor, role, targetRole, body string
		status                              int
	}{
		{"old-client", "admin", roleAdmin, roleUser, "", 400},
		{"wrong-confirmation", "admin", roleAdmin, roleUser, `{"confirmUserId":"other"}`, 400},
		{"self", "target", roleSuperAdmin, roleSuperAdmin, `{"confirmUserId":"target"}`, 400},
		{"protected", "admin", roleAdmin, roleSuperAdmin, `{"confirmUserId":"target"}`, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helper := newAdminUserTicketNotificationTestHelper(t)
			helper.DBManager.DB.User.Create().SetID("target").SetName("Target").SetEmail("target@example.test").SetRole(userSchema.Role(tc.targetRole)).SaveX(t.Context())
			app := fiber.New()
			app.Use(func(c fiber.Ctx) error { c.Locals("userID", tc.actor); c.Locals("userRole", tc.role); return c.Next() })
			app.Delete("/users/:target_user_id", handleDeleteUser(helper, nil, ""))
			req := httptest.NewRequest(http.MethodDelete, "/users/target", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			resp, err := app.Test(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			if resp.StatusCode != tc.status {
				body, _ := io.ReadAll(resp.Body)
				t.Fatalf("status=%d body=%s", resp.StatusCode, body)
			}
			if helper.DBManager.DB.User.GetX(t.Context(), "target").Banned {
				t.Fatal("rejected deletion changed account")
			}
		})
	}
}

func TestDeleteUserFailureKeepsAccountAndBindings(t *testing.T) {
	helper, manager, ctx := newAdminUserIntegrationSessionHelper(t)
	helper.DBManager.DB = newAdminUserTicketNotificationTestHelper(t).DBManager.DB
	db := helper.DBManager.DB
	db.User.Create().SetID("target").SetName("Target").SetEmail("target@example.test").SetKratosIdentityID("identity-target").SaveX(ctx)
	db.SocialPlatformInfo.Create().SetPlatform("qq").SetPlatformUserID("123456789").SetUserID("target").SaveX(ctx)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	t.Cleanup(server.Close)
	helper.SessionHandler.KratosAdminURL = server.URL
	if _, err := permanentlyDeleteUser(ctx, helper, nil, "admin", roleSuperAdmin, "target", ""); err == nil {
		t.Fatal("provider failure was ignored")
	}
	if db.User.GetX(ctx, "target").Banned || db.SocialPlatformInfo.Query().CountX(ctx) != 1 {
		t.Fatal("failed deletion did not roll back")
	}
	if err := manager.Redis.Set(ctx, harukiRedis.InheritActiveKeyPrefix+"target", "running-job", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	if _, err := permanentlyDeleteUser(ctx, helper, nil, "admin", roleSuperAdmin, "target", ""); err == nil {
		t.Fatal("deleted account during active transfer")
	}
	if _, err := db.User.Get(ctx, "target"); postgresql.IsNotFound(err) {
		t.Fatal("active account disappeared")
	}
}

func TestPermanentDeletionDoesNotCommitWhenAvatarCleanupCannotBeQueued(t *testing.T) {
	helper, _, ctx := newAdminUserIntegrationSessionHelper(t)
	db := newAdminUserTicketNotificationTestHelper(t).DBManager.DB
	helper.DBManager.DB = db
	dir := t.TempDir()
	const filename = "2265ef0c-23e6-43ca-b90e-980b6dc2b4e4.png"
	file := filepath.Join(dir, filename)
	if err := os.WriteFile(file, []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".pending-avatar-deletions"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	db.User.Create().SetID("target").SetName("Target").SetEmail("target@example.test").SetAvatarPath(filename).ExecX(ctx)
	if _, err := permanentlyDeleteUser(ctx, helper, nil, "actor", roleSuperAdmin, "target", dir); err == nil {
		t.Fatal("account deletion proceeded when cleanup could not be queued")
	}
	if db.User.GetX(ctx, "target").Banned {
		t.Fatal("failed cleanup changed the account")
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("failed cleanup removed the avatar: %v", err)
	}
}
