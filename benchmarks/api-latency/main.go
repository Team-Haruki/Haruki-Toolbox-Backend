// Local-only benchmark fixture. Registers the project's unmodified read handlers.
package main

import (
	"context"
	"database/sql"
	_ "embed"
	"log"
	"os"

	ent "entgo.io/ent/dialect/sql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/misc"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/public"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/sponsor"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/tickets"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usersponsor"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/usertickets"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/api"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/codec/jsoncodec"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/catalog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/nuverserestore"
	"github.com/gofiber/fiber/v3"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	_ "github.com/lib/pq"
)

const dsn = "postgres://postgres:local-bench@127.0.0.1:35432/languagebench?sslmode=disable"

// describe_exec describes each statement anew, preserving type-aware encoding
// without reusing a named prepared statement across requests.
func openToolboxDB(mode string) (*sql.DB, string) {
	if mode == "" || mode == "pq" {
		db, err := sql.Open("postgres", dsn)
		if err != nil {
			log.Fatal(err)
		}
		return db, "38081"
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		log.Fatal(err)
	}
	port := "38083"
	switch mode {
	case "pgx-cache":
		cfg.DefaultQueryExecMode = pgx.QueryExecModeCacheStatement
		cfg.StatementCacheCapacity = 100
	case "pgx-no-cache", "pgx-exec":
		cfg.DefaultQueryExecMode = pgx.QueryExecModeDescribeExec
		cfg.StatementCacheCapacity = 0
		cfg.DescriptionCacheCapacity = 0
		port = "38084"
		if mode == "pgx-exec" {
			cfg.DefaultQueryExecMode = pgx.QueryExecModeExec
			port = "38085"
		}
	default:
		log.Fatalf("unknown BENCH_GO_DRIVER %q", mode)
	}
	return stdlib.OpenDB(*cfg), port
}

// pg_prepared_statements is session-local. Probe the same connection that
// executed the parameterized query before allowing measurements to proceed.
func verifyCache(db *sql.DB, want int) {
	const probe = "SELECT $1::int AS bench_cache_probe"
	conn, err := db.Conn(context.Background())
	if err != nil {
		log.Fatal(err)
	}
	defer conn.Close()
	var value, count int
	if err := conn.QueryRowContext(context.Background(), probe, 1).Scan(&value); err != nil {
		log.Fatal(err)
	}
	if err := conn.QueryRowContext(context.Background(), "SELECT count(*) FROM pg_prepared_statements WHERE statement=$1", probe).Scan(&count); err != nil {
		log.Fatal(err)
	}
	if value != 1 || count != want {
		log.Fatalf("prepared probe returned %d, count=%d, expected %d", value, count, want)
	}
	log.Printf("prepared probe count=%d", count)
}

//go:embed public-config.json
var publicConfig []byte

func main() {
	ctx := context.Background()
	mode := os.Getenv("BENCH_GO_DRIVER")
	db, port := openToolboxDB(mode)
	db.SetMaxOpenConns(16)
	db.SetMaxIdleConns(16)
	client := postgresql.NewClient(postgresql.Driver(ent.OpenDB("postgres", db)))
	if len(os.Args) == 2 && os.Args[1] == "schema" {
		if err := client.Schema.Create(ctx); err != nil {
			log.Fatal(err)
		}
		return
	}
	expected := 0
	if mode == "pgx-cache" {
		expected = 1
	}
	verifyCache(db, expected)
	pool, err := gamedata.NewPool(ctx, gamedata.PoolConfig{URL: dsn, MaxConns: 16})
	if err != nil {
		log.Fatal(err)
	}
	if len(os.Args) == 2 && os.Args[1] == "game-schema" {
		if _, err := gamedata.EnsureSchema(ctx, pool, true, catalog.Suite(), catalog.Mysekai()); err != nil {
			log.Fatal(err)
		}
		return
	}
	rc := redis.NewRedisClient(config.RedisConfig{Host: "127.0.0.1", Port: 36379}, "")
	s := api.NewSessionHandler(rc.Redis, "")
	s.DBClient = client
	s.ConfigureAuthProxy(true, "X-Bench-Proxy", "local-fixture-only", "X-Kratos-Identity-Id", "X-User-Name", "X-User-Email", "X-User-Email-Verified", "X-User-Id")
	s.ConfigureAuthProxySessionHeader("X-Session-Id")
	app := fiber.New(fiber.Config{JSONEncoder: jsoncodec.Marshal})
	app.Use(func(c fiber.Ctx) error {
		if c.Method() != "GET" {
			return c.SendStatus(405)
		}
		return c.Next()
	})
	var harvestFiles map[string]string
	if paths := os.Getenv("BENCH_HARVEST_SCHEMAS"); paths != "" {
		if err := jsoncodec.Unmarshal([]byte(paths), &harvestFiles); err != nil {
			log.Fatal(err)
		}
	}
	harvest, err := nuverserestore.NewMysekai(harvestFiles)
	if err != nil {
		log.Fatal(err)
	}
	h := &api.HarukiToolboxRouterHelpers{Router: app, DBManager: &database.HarukiToolboxDBManager{DB: client, Redis: rc, GameData: gamedata.NewServiceWithRestore(pool, harvest)}, SessionHandler: s, PrivateAPIToken: "local-fixture-only", PrivateAPIUserAgent: "bench"}
	var snapshot runtimeconfig.Snapshot
	if err := jsoncodec.Unmarshal(publicConfig, &snapshot); err != nil {
		log.Fatal(err)
	}
	snapshot.PrivateAPIToken = "local-fixture-only"
	snapshot.PrivateAPIUserAgent = "bench"
	h.RuntimeConfig = runtimeconfig.New(snapshot, runtimeconfig.NewRedisStore(rc))
	public.RegisterPublicRoutes(h)
	misc.RegisterMiscRoutes(h, misc.AssetsConfig{}, upload.NewSuiteRestoreService(upload.SuiteRestoreServiceOptions{}))
	usersponsor.RegisterRoutes(h, usersponsor.OAuthConfig{}, sponsor.AfdianConfig{})
	usertickets.RegisterUserTicketRoutes(h, tickets.NotificationConfig{})
	log.Fatal(app.Listen("127.0.0.1:" + port))
}
