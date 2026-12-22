package webhook

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/enttest"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql/webhooksubscription"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"

	"github.com/alicebob/miniredis/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/golang-jwt/jwt/v5"
	_ "github.com/mattn/go-sqlite3"
	goredis "github.com/redis/go-redis/v9"

	harukiAPIHelper "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
)

func TestRegisteredWebhookBoundsSubscriptionWritesAndPages(t *testing.T) {
	ctx := t.Context()
	db := enttest.Open(t, "sqlite3", "file:"+t.Name()+"?mode=memory&cache=shared&_fk=1")
	defer db.Close()
	cache := miniredis.RunT(t)
	rdb := goredis.NewClient(&goredis.Options{Addr: cache.Addr()})
	defer rdb.Close()
	redis := &harukiRedis.HarukiRedisManager{Redis: rdb}
	app := fiber.New()
	helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{Router: app, DBManager: &database.HarukiToolboxDBManager{DB: db, Redis: redis}}
	const endpoint, other, secret = "partner", "other-partner", "fixture-webhook-signing-secret"
	helper.SetWebhookJWTSecret(secret)
	for _, id := range []string{endpoint, other} {
		db.WebhookEndpoint.Create().SetID(id).SetCredential("fixture-credential").SetCallbackURL("https://example.test/").SetEnabled(true).ExecX(ctx)
	}
	db.WebhookSubscription.Create().SetWebhookID(other).SetUserID("999").SetServer("jp").SetDataType("suite").ExecX(ctx)
	RegisterWebhookRoutes(helper)
	token := mustSignHS256Token(t, jwt.MapClaims{"_id": endpoint, "credential": "fixture-credential"}, secret)
	request := func(method, path string, want int) *http.Response {
		t.Helper()
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set(TokenHeaderName, token)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		if resp.StatusCode != want {
			t.Fatalf("%s %s returned %d, want %d", method, path, resp.StatusCode, want)
		}
		return resp
	}
	request(http.MethodPut, "/api/webhook/jp/suite/invalid", http.StatusBadRequest)
	request(http.MethodPut, "/api/webhook/jp/suite/00012", http.StatusOK)
	request(http.MethodPut, "/webhook/jp/suite/12", http.StatusOK)
	request(http.MethodPut, "/api/webhook/jp/suite/13", http.StatusOK)
	db.WebhookSubscription.Create().SetWebhookID(endpoint).SetUserID(strings.Repeat("x", 256)).SetServer("jp").SetDataType("suite").ExecX(ctx)
	key := redis.KeyBuilder().BuildWebhookSubscriptionWriteKey(endpoint)
	if count := rdb.Get(ctx, key).Val(); count != "3" {
		t.Fatalf("validation consumed registration quota or the aliases used distinct quotas: %q", count)
	}
	decode := func(resp *http.Response, uid string) {
		t.Helper()
		var rows []postgresql.WebhookSubscriber
		if err := json.UnmarshalRead(resp.Body, &rows); err != nil || len(rows) != 1 || rows[0].UID != uid {
			t.Fatalf("subscription page = %v, err=%v", rows, err)
		}
	}
	first := request(http.MethodGet, "/api/webhook/subscribers?page_size=1", http.StatusOK)
	decode(first, "13")
	cursor := first.Header.Get("X-Next-Before-ID")
	if cursor == "" {
		t.Fatal("page did not advertise a continuation")
	}
	last := request(http.MethodGet, "/api/webhook/subscribers?page_size=1&before_id="+cursor, http.StatusOK)
	decode(last, "12")
	if last.Header.Get("X-Next-Before-ID") != "" {
		t.Fatal("last page advertised an extra page")
	}
	for _, query := range []string{"before_id=0", "page_size=invalid", "page_size=501"} {
		request(http.MethodGet, "/api/webhook/subscribers?"+query, http.StatusBadRequest)
	}
	helper.DBManager.Redis = nil
	request(http.MethodPut, "/api/webhook/jp/suite/14", http.StatusServiceUnavailable)
	helper.DBManager.Redis = redis
	if err := rdb.Set(ctx, key, "invalid-counter", time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, "/api/webhook/jp/suite/14", http.StatusServiceUnavailable)
	if err := rdb.Set(ctx, key, webhookRegistrationPerMinute, time.Minute).Err(); err != nil {
		t.Fatal(err)
	}
	request(http.MethodPut, "/api/webhook/jp/suite/14", http.StatusTooManyRequests)
	request(http.MethodDelete, "/api/webhook/jp/suite/00012", http.StatusOK)
	cache.FastForward(time.Minute)
	if count := db.WebhookSubscription.Query().Where(webhooksubscription.WebhookIDEQ(endpoint), webhooksubscription.UserIDEQ("14")).CountX(ctx); count != 0 {
		t.Fatalf("rejected subscription requests wrote %d rows", count)
	}
	request(http.MethodPut, "/api/webhook/jp/suite/14", http.StatusOK)

	db.WebhookEndpoint.UpdateOneID(endpoint).SetEnabled(false).ExecX(ctx)
	before := db.WebhookSubscription.Query().CountX(ctx)
	request(http.MethodGet, "/api/webhook/subscribers", http.StatusForbidden)
	request(http.MethodPut, "/webhook/jp/suite/15", http.StatusForbidden)
	request(http.MethodDelete, "/api/webhook/jp/suite/14", http.StatusForbidden)
	if after := db.WebhookSubscription.Query().CountX(ctx); after != before {
		t.Fatalf("a disabled endpoint changed its subscriptions: %d, then %d", before, after)
	}
	db.WebhookEndpoint.UpdateOneID(endpoint).SetEnabled(true).ExecX(ctx)
	request(http.MethodDelete, "/api/webhook/jp/suite/14", http.StatusOK)
}

func TestValidateWebhookUser(t *testing.T) {
	t.Run("missing token takes precedence over secret configuration", func(t *testing.T) {
		helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{}
		app := fiber.New()
		app.Get("/",
			ValidateWebhookUser(helper),
			func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) },
		)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusUnauthorized {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusUnauthorized)
		}
	})

	t.Run("missing webhook token header", func(t *testing.T) {
		helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{}
		helper.SetWebhookJWTSecret("test-secret")
		app := fiber.New()
		app.Get("/",
			ValidateWebhookUser(helper),
			func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) },
		)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusUnauthorized {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusUnauthorized)
		}
	})

	t.Run("invalid jwt token", func(t *testing.T) {
		helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{}
		helper.SetWebhookJWTSecret("test-secret")
		app := fiber.New()
		app.Get("/",
			ValidateWebhookUser(helper),
			func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) },
		)

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Haruki-Suite-Webhook-Token", "not-a-jwt")
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusForbidden {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusForbidden)
		}
	})

	t.Run("token payload missing required fields", func(t *testing.T) {
		helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{}
		helper.SetWebhookJWTSecret("test-secret")
		app := fiber.New()
		app.Get("/",
			ValidateWebhookUser(helper),
			func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) },
		)

		tokenStr := mustSignHS256Token(t, jwt.MapClaims{
			"foo": "bar",
		}, "test-secret")

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Haruki-Suite-Webhook-Token", tokenStr)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusForbidden {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusForbidden)
		}
	})

	t.Run("unsupported signing method rejected", func(t *testing.T) {
		helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{}
		helper.SetWebhookJWTSecret("test-secret")
		app := fiber.New()
		app.Get("/",
			ValidateWebhookUser(helper),
			func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) },
		)

		token := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{
			"_id":        "id",
			"credential": "cred",
		})
		tokenStr, err := token.SignedString(jwt.UnsafeAllowNoneSignatureType)
		if err != nil {
			t.Fatalf("SignedString returned error: %v", err)
		}

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Haruki-Suite-Webhook-Token", tokenStr)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusForbidden {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusForbidden)
		}
	})

	t.Run("runtime secret update takes effect immediately", func(t *testing.T) {
		helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{}
		helper.SetWebhookJWTSecret("test-secret")

		app := fiber.New()
		app.Get("/",
			ValidateWebhookUser(helper),
			func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) },
		)

		reqBefore := httptest.NewRequest(http.MethodGet, "/", nil)
		respBefore, err := app.Test(reqBefore)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if respBefore.StatusCode != fiber.StatusUnauthorized {
			t.Fatalf("status code = %d, want %d", respBefore.StatusCode, fiber.StatusUnauthorized)
		}

		helper.SetWebhookJWTSecret("")

		reqAfter := httptest.NewRequest(http.MethodGet, "/", nil)
		token := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"_id": "fixture", "credential": "fixture"})
		signed, err := token.SignedString([]byte("test-secret"))
		if err != nil {
			t.Fatal(err)
		}
		reqAfter.Header.Set(TokenHeaderName, signed)
		respAfter, err := app.Test(reqAfter)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if respAfter.StatusCode != fiber.StatusInternalServerError {
			t.Fatalf("status code = %d, want %d", respAfter.StatusCode, fiber.StatusInternalServerError)
		}
	})

	t.Run("nil db client returns internal error after token validation", func(t *testing.T) {
		helper := &harukiAPIHelper.HarukiToolboxRouterHelpers{}
		helper.SetWebhookJWTSecret("test-secret")
		app := fiber.New()
		app.Get("/",
			ValidateWebhookUser(helper),
			func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) },
		)

		tokenStr := mustSignHS256Token(t, jwt.MapClaims{
			"_id":        "id",
			"credential": "cred",
		}, "test-secret")

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Haruki-Suite-Webhook-Token", tokenStr)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusInternalServerError {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusInternalServerError)
		}
	})

	t.Run("valid webhook token authenticates against postgresql", func(t *testing.T) {
		helper := newWebhookRouteTestHelper(t)
		helper.SetWebhookJWTSecret("test-secret")

		if _, err := helper.DBManager.DB.WebhookEndpoint.Create().
			SetID("507f1f77bcf86cd799439011").
			SetCredential("cred-1").
			SetCallbackURL("https://example.com/webhook").
			Save(context.Background()); err != nil {
			t.Fatalf("create webhook endpoint returned error: %v", err)
		}

		app := fiber.New()
		app.Get("/",
			ValidateWebhookUser(helper),
			func(c fiber.Ctx) error { return c.SendStatus(fiber.StatusNoContent) },
		)

		tokenStr := mustSignHS256Token(t, jwt.MapClaims{
			"_id":        "507f1f77bcf86cd799439011",
			"credential": "cred-1",
		}, "test-secret")

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("X-Haruki-Suite-Webhook-Token", tokenStr)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusNoContent {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusNoContent)
		}
	})
}

func TestResolveWebhookIDFromLocals(t *testing.T) {
	t.Run("missing local returns unauthorized response", func(t *testing.T) {
		app := fiber.New()
		app.Get("/", func(c fiber.Ctx) error {
			if _, ok := resolveWebhookIDFromLocals(c); !ok {
				return nil
			}
			return c.SendStatus(fiber.StatusNoContent)
		})

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusUnauthorized {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusUnauthorized)
		}
	})

	t.Run("valid local passes", func(t *testing.T) {
		app := fiber.New()
		app.Use(func(c fiber.Ctx) error {
			c.Locals("webhook_id", "test-webhook")
			return c.Next()
		})
		app.Get("/", func(c fiber.Ctx) error {
			webhookID, ok := resolveWebhookIDFromLocals(c)
			if !ok {
				return nil
			}
			if webhookID != "test-webhook" {
				return c.SendStatus(fiber.StatusInternalServerError)
			}
			return c.SendStatus(fiber.StatusNoContent)
		})

		req := httptest.NewRequest(http.MethodGet, "/", nil)
		resp, err := app.Test(req)
		if err != nil {
			t.Fatalf("app.Test returned error: %v", err)
		}
		if resp.StatusCode != fiber.StatusNoContent {
			t.Fatalf("status code = %d, want %d", resp.StatusCode, fiber.StatusNoContent)
		}
	})
}

func mustSignHS256Token(t *testing.T, claims jwt.MapClaims, secret string) string {
	t.Helper()
	token := jwt.NewWithClaims(jwt.SigningMethodHS256, claims)
	tokenStr, err := token.SignedString([]byte(secret))
	if err != nil {
		t.Fatalf("SignedString returned error: %v", err)
	}
	return tokenStr
}

func newWebhookRouteTestHelper(t *testing.T) *harukiAPIHelper.HarukiToolboxRouterHelpers {
	t.Helper()

	dsn := "file:webhook-route-test?mode=memory&cache=shared&_fk=1"
	client := enttest.Open(t, "sqlite3", dsn)
	t.Cleanup(func() {
		_ = client.Close()
	})

	return &harukiAPIHelper.HarukiToolboxRouterHelpers{
		DBManager: &database.HarukiToolboxDBManager{
			DB: client,
		},
	}
}
