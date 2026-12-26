package usergamebindings

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	api "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/catalog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/pgtest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/redis/go-redis/v9"
)

// Whoever the owner shares an account with does not see its payments, even when
// the field policy names them.
func TestPaymentsAreForTheOwnerAlone(t *testing.T) {
	dsn := pgtest.Schema(t, "GAMEDATA_RECOMMEND_TEST_PG")
	ctx := t.Context()
	pool, err := gamedata.NewPool(ctx, gamedata.PoolConfig{URL: dsn, MaxConns: 2})
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := gamedata.EnsureSchema(ctx, pool, true, catalog.Mysekai()); err != nil {
		t.Fatal(err)
	}
	service := gamedata.NewService(pool)
	fixture := map[string]any{
		"upload_time":        time.Now().Add(-time.Minute).Unix(),
		"userBillingRefunds": []int{4},
		"userMysekaiGates":   []int{3},
	}
	if _, err := service.Mysekai().Write(ctx, 123, "jp", fixture, gamedata.WriteMysekai, service.Limits()); err != nil {
		t.Fatal(err)
	}

	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	for _, id := range []string{"owner", "guest"} {
		db.User.Create().SetID(id).SetName(id).SetEmail(id + "@example.test").ExecX(ctx)
	}
	db.GameAccountBinding.Create().SetServer("jp").SetGameUserID("123").SetVerified(true).SetUserID("owner").ExecX(ctx)
	db.GameAccountDataGrant.Create().SetOwnerUserID("owner").SetGranteeUserID("guest").SetServer("jp").SetGameUserID("123").
		SetDataType("mysekai").SetExpiresAt(time.Now().Add(time.Hour)).ExecX(ctx)
	client := redis.NewClient(&redis.Options{Addr: miniredis.RunT(t).Addr()})
	defer client.Close()
	manager := &harukiRedis.HarukiRedisManager{Redis: client}
	helper := &api.HarukiToolboxRouterHelpers{
		DBManager: &database.HarukiToolboxDBManager{DB: db, Redis: manager, GameData: service},
		RuntimeConfig: runtimeconfig.New(
			runtimeconfig.Snapshot{AllowedKeys: []string{"userBillingRefunds", "userMysekaiGates"}},
			runtimeconfig.NewRedisStore(manager),
		),
	}
	for reader, payments := range map[string]bool{"owner": true, "guest": false} {
		app := fiber.New()
		app.Get("/:server/:game_user_id/:data_type", func(c fiber.Ctx) error {
			c.Locals("userID", reader)
			return c.Next()
		}, handleGetOwnedGameAccountData(helper))
		resp, err := app.Test(httptest.NewRequest(http.MethodGet, "/jp/123/mysekai", nil))
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "userMysekaiGates") ||
			strings.Contains(string(body), "userBillingRefunds") != payments {
			t.Errorf("%s: status %d: %s, %v", reader, resp.StatusCode, body, err)
		}
	}
}
