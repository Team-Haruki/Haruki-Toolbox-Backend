package bootstrap

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	entsql "entgo.io/ent/dialect/sql"
	"entgo.io/ent/dialect/sql/schema"
	harukiConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/config"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/idp"
	harukiDatabaseManager "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database"
	harukiGameData "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata"
	gamedataCatalog "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata/catalog"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/idppg"
	neopgManager "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/neopg"
	dbManager "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/postgresql"
	harukiRedis "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/redis"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/nuverserestore"
	harukiSekaiAPIClient "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/game/sekaiapi"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	perfdebug "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/perfdebug"
	harukiSMTP "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/smtp"
	harukiVersion "github.com/Team-Haruki/Haruki-Toolbox-Backend/version"

	"github.com/gofiber/fiber/v3"
	_ "github.com/lib/pq"
)

// keepUnknownSchema goes with every Schema.Create. By default ent keeps columns
// and indexes that it does not know, but drops CHECK constraints: those that an
// operator or another service added would be gone after the next start.
var keepUnknownSchema = schema.WithSkipChanges(schema.DropColumn | schema.DropIndex | schema.DropCheck)

// applicationResources is a bootstrap-only record of concrete process
// resources. It deliberately stays private to the composition root and is not
// passed into business modules as a dependency container.
type applicationResources struct {
	mysekaiRestorer *nuverserestore.MysekaiRestorer
	logger          *harukiLogger.Logger
	sekaiAPIClient  *harukiSekaiAPIClient.HarukiSekaiAPIClient
	redisClient     *harukiRedis.HarukiRedisManager
	toolboxSQLDB    *sql.DB
	hydraGrantLocks *sql.DB
	toolboxClient   *dbManager.Client
	gameDataPool    *harukiGameData.Pool
	gameDataService *harukiGameData.Service
	smtpClient      *harukiSMTP.HarukiSMTPClient
	fiberApp        *fiber.App
	internalApp     *fiber.App // nil without backend.internal_port
	databaseManager *harukiDatabaseManager.HarukiToolboxDBManager
	botSQLDB        *sql.DB
	identitySQLDB   *sql.DB
	identityStore   *idp.Store // nil without idp.db_url
}

// acquireApplicationResources opens the long-lived resources needed before
// HTTP/module assembly. Each closer is registered immediately after acquisition
// so a later Build failure unwinds the exact subset that was opened.
func acquireApplicationResources(cfg harukiConfig.Config, owner *Application) (*applicationResources, error) {
	restorer, restoreErr := nuverserestore.NewMysekaiWithLimit(cfg.MysekaiRestore.StructuresFile, cfg.UploadLimits.MaxRestoredRows)
	if restoreErr != nil {
		return nil, restoreErr
	}
	resources := &applicationResources{mysekaiRestorer: restorer}

	loggerWriter, closeMainLogFile, err := openMainLogWriter(cfg.Backend.MainLogFile)
	if err != nil {
		return nil, fmt.Errorf("open main log file: %w", err)
	}
	owner.addResourceCloser("main log file", closeMainLogFile)

	// Set global log level and file writer for NewLoggerFromGlobal.
	harukiLogger.SetGlobalLogLevel(cfg.Backend.LogLevel)
	harukiLogger.SetGlobalFileWriter(loggerWriter)
	perfdebug.SetEnabled(cfg.Backend.ProfilingEnabled)

	resources.logger = harukiLogger.NewLogger("Main", cfg.Backend.LogLevel, loggerWriter)
	resources.logger.Infof("%s", fmt.Sprintf("========================= Haruki Toolbox Backend %s =========================", harukiVersion.Version))
	resources.logger.Infof("Build commit: %s, built at: %s", harukiVersion.Commit, harukiVersion.BuildDate)
	resources.logger.Infof("Powered By Haruki Dev Team")
	for _, warning := range configurationWarnings(cfg) {
		resources.logger.Warnf("%s", warning)
	}

	resources.sekaiAPIClient = harukiSekaiAPIClient.NewHarukiSekaiAPIClientWithOptions(cfg.SekaiAPI.APIEndpoint, cfg.SekaiAPI.APIToken, sekaiAPIOptions(cfg.SekaiAPI))

	resources.redisClient = harukiRedis.NewRedisClient(cfg.Redis, cfg.UserSystem.SessionSignToken)
	owner.addResourceCloser("Redis", resources.redisClient.Close)
	redisCtx, cancelRedisInit := startupContext()
	if err := ensureRedisReady(redisCtx, resources.redisClient); err != nil {
		cancelRedisInit()
		return nil, fmt.Errorf("init Redis: %w", err)
	}
	cancelRedisInit()

	resources.toolboxSQLDB, err = openToolboxSQLDB(cfg.UserSystem.DBType, cfg.UserSystem.DBURL, 50, 10)
	if err != nil {
		return nil, fmt.Errorf("init PostgreSQL: %w", err)
	}
	resources.toolboxClient = dbManager.NewClient(dbManager.Driver(entsql.OpenDB(cfg.UserSystem.DBType, resources.toolboxSQLDB)))
	owner.addResourceCloser("Toolbox PostgreSQL", resources.toolboxClient.Close)
	if err := prepareToolboxDatabase(cfg, resources.toolboxClient, resources.logger); err != nil {
		return nil, err
	}
	// Hydra reservation holders read and audit through the Toolbox query pool.
	// Give advisory locks their own pool so those operations can make progress.
	resources.hydraGrantLocks, err = openToolboxSQLDB(cfg.UserSystem.DBType, cfg.UserSystem.DBURL, 24, 2)
	if err != nil {
		return nil, fmt.Errorf("initialize Hydra grant lock pool")
	}
	owner.addResourceCloser("Hydra grant lock pool", resources.hydraGrantLocks.Close)

	// Game data is a required PostgreSQL dependency.
	if cfg.GameData.URL == "" {
		return nil, fmt.Errorf("game_data.url is required")
	}
	gameDataCtx, cancelGameDataInit := startupContext()
	resources.gameDataPool, err = harukiGameData.NewPool(gameDataCtx, harukiGameData.PoolConfig{
		URL:      cfg.GameData.URL,
		MaxConns: int32(cfg.GameData.MaxConns),
		MinConns: int32(cfg.GameData.MinConns),
	})
	cancelGameDataInit()
	if err != nil {
		return nil, fmt.Errorf("init game data PostgreSQL: %w", err)
	}
	owner.addResourceCloser("Game Data PostgreSQL", resources.gameDataPool.Close)
	resources.gameDataService = harukiGameData.NewServiceWithRestore(
		resources.gameDataPool, resources.mysekaiRestorer,
	)
	gameDataLimits := harukiGameData.DefaultLimits()
	gameDataLimits.MaxCompactColumns = cfg.UploadLimits.MaxCompactColumns
	resources.gameDataService.SetLimits(gameDataLimits)

	schemaCtx, cancelGameDataSchema := startupContext()
	states, schemaErr := harukiGameData.EnsureSchema(
		schemaCtx, resources.gameDataPool, cfg.Backend.AutoMigrate,
		gamedataCatalog.Suite(), gamedataCatalog.Mysekai(),
	)
	cancelGameDataSchema()
	if schemaErr != nil {
		return nil, fmt.Errorf("init game data schema: %w", schemaErr)
	}
	for _, st := range states {
		switch {
		case st.Created:
			resources.logger.Infof("game data table %s created from catalog %s", st.Table, st.Checksum)
		case len(st.UnknownColumns) > 0:
			// Not fatal: a rollback leaves columns this build no longer
			// names, and their rows stay readable.
			resources.logger.Warnf("game data table %s has %d column(s) this build does not know (first: %s)",
				st.Table, len(st.UnknownColumns), st.UnknownColumns[0])
		default:
			resources.logger.Infof("game data table %s matches catalog %s", st.Table, st.Checksum)
		}
	}

	resources.smtpClient = harukiSMTP.NewSMTPClient(cfg.UserSystem.SMTP)
	resources.databaseManager = harukiDatabaseManager.NewHarukiToolboxDBManager(
		resources.toolboxClient,
		resources.redisClient,
		resources.gameDataService,
	)
	return resources, nil
}

func prepareToolboxDatabase(cfg harukiConfig.Config, entClient *dbManager.Client, logger *harukiLogger.Logger) error {
	if cfg.Backend.AutoMigrate {
		schemaCtx, cancelSchema := startupContext()
		if err := entClient.Schema.Create(schemaCtx, keepUnknownSchema); err != nil {
			cancelSchema()
			return fmt.Errorf("create schema resources: %w", err)
		}
		cancelSchema()
		logger.Infof("auto schema migration completed")
	} else {
		logger.Infof("auto schema migration disabled")
		existsCtx, cancelExists := startupContext()
		exists, existsErr := usersTableExists(existsCtx, entClient)
		cancelExists()
		if existsErr != nil {
			return fmt.Errorf("check schema state when auto_migrate disabled: %w", existsErr)
		}
		if !exists {
			return fmt.Errorf("database schema is not initialized (users table missing) while backend.auto_migrate=false")
		}
	}

	usersSchemaCtx, cancelUsersSchema := startupContext()
	if err := ensureUsersSchemaCompatibility(usersSchemaCtx, entClient, cfg.Backend.AutoMigrate); err != nil {
		cancelUsersSchema()
		return fmt.Errorf("ensure users schema compatibility: %w", err)
	}
	cancelUsersSchema()

	uploadSchemaCtx, cancelUploadSchema := startupContext()
	if err := validateUploadGrantSchema(uploadSchemaCtx, entClient); err != nil {
		cancelUploadSchema()
		return fmt.Errorf("validate upload grant schema: %w", err)
	}
	if err := validateUploadLogSchema(uploadSchemaCtx, entClient); err != nil {
		cancelUploadSchema()
		return err
	}
	if err := validateSponsorDurationSchema(uploadSchemaCtx, entClient); err != nil {
		cancelUploadSchema()
		return err
	}
	if err := validateFriendGroupLinkSchema(uploadSchemaCtx, entClient); err != nil {
		cancelUploadSchema()
		return err
	}
	if strings.TrimSpace(cfg.InheritVault.MasterKeyFile) != "" {
		if _, err := entClient.InheritVaultTombstone.Query().Limit(1).IDs(uploadSchemaCtx); err != nil {
			cancelUploadSchema()
			return fmt.Errorf("check inherit_vault_tombstones; apply the Toolbox Ent schema migration: %w", err)
		}
	}
	if err := ensureCanonicalGameAccountBindings(uploadSchemaCtx, entClient.SQLDB(), cfg.Backend.AutoMigrate); err != nil {
		cancelUploadSchema()
		return fmt.Errorf("ensure canonical game account identities: %w", err)
	}
	cancelUploadSchema()
	grantsCleanupCtx, cancelGrantsCleanup := startupContext()
	if deleted, err := entClient.CleanupExpiredGameAccountDataGrants(grantsCleanupCtx, time.Now().UTC()); err != nil {
		logger.Warnf("failed to cleanup expired game account data grants: %v", err)
	} else if deleted > 0 {
		logger.Infof("cleaned up %d expired game account data grant(s)", deleted)
	}
	cancelGrantsCleanup()
	return nil
}

// acquireHTTPResources constructs the Fiber apps and owns the optional
// access-log file, which each of them opens for itself.
func (r *applicationResources) acquireHTTPResources(cfg harukiConfig.Config, owner *Application) error {
	app, closeAccessLogFile, err := newFiberApp(cfg)
	if err != nil {
		return err
	}
	r.fiberApp = app
	owner.addResourceCloser("access log file", closeAccessLogFile)
	if cfg.Backend.InternalPort == 0 {
		return nil
	}
	r.internalApp, closeAccessLogFile, err = newInternalFiberApp(cfg)
	if err != nil {
		return err
	}
	owner.addResourceCloser("access log file of the internal port", closeAccessLogFile)
	return nil
}

// acquireBotDatabase opens the independent HarukiBot Ent database when configured.
func (r *applicationResources) acquireBotDatabase(cfg harukiConfig.Config, owner *Application) error {
	botDBURL := strings.TrimSpace(cfg.HarukiBot.DBURL)
	if botDBURL == "" {
		return nil
	}

	botSQLDB, err := openTunedSQLDB(cfg.UserSystem.DBType, botDBURL, 20, 5)
	if err != nil {
		return fmt.Errorf("init Bot PostgreSQL: %w", err)
	}
	r.botSQLDB = botSQLDB
	botClient := neopgManager.NewClient(neopgManager.Driver(entsql.OpenDB(cfg.UserSystem.DBType, botSQLDB)))
	owner.addResourceCloser("Bot PostgreSQL", botClient.Close)
	if cfg.Backend.AutoMigrate {
		botSchemaCtx, cancelBotSchema := startupContext()
		if err := botClient.Schema.Create(botSchemaCtx, keepUnknownSchema); err != nil {
			cancelBotSchema()
			return fmt.Errorf("create bot schema resources: %w", err)
		}
		cancelBotSchema()
		r.logger.Infof("bot schema migration completed")
	}
	r.databaseManager.BotDB = botClient
	return nil
}

// acquireIdentityStore opens the identity state database when configured. Only
// sign-ins need it, so the backend also starts while it does not answer; the
// maintenance worker then prepares the tables. A database that answers and still
// cannot be prepared stays that way until somebody repairs it. If Kratos reports
// sign-ins, all of them would fail until then, so the backend refuses to start.
func (r *applicationResources) acquireIdentityStore(cfg harukiConfig.Config, owner *Application) error {
	dbURL := strings.TrimSpace(cfg.IDP.DBURL)
	if dbURL == "" {
		return nil
	}
	db, err := openTunedSQLDB(cfg.UserSystem.DBType, dbURL, 10, 2)
	if err != nil {
		return fmt.Errorf("init identity state PostgreSQL: %w", err)
	}
	r.identitySQLDB = db
	client := idppg.NewClient(idppg.Driver(entsql.OpenDB(cfg.UserSystem.DBType, db)))
	owner.addResourceCloser("identity state PostgreSQL", client.Close)
	r.identityStore = idp.NewStore(client, cfg.Backend.AutoMigrate)
	ctx, cancel := startupContext()
	defer cancel()
	if err := r.identityStore.Migrate(ctx); err != nil {
		if cfg.IDP.LoginHookToken != "" && db.PingContext(ctx) == nil {
			return fmt.Errorf("prepare the tables of ent/idp in idp.db_url (backend.auto_migrate=%t): %w", cfg.Backend.AutoMigrate, err)
		}
		r.logger.Errorf("Sign-ins will not be recorded until this works: %v", err)
	}
	return nil
}

// sekaiAPIOptions converts the seconds-based config into client options; zero
// values fall through to the client defaults.
func sekaiAPIOptions(cfg harukiConfig.SekaiAPIConfig) harukiSekaiAPIClient.Options {
	byServer := make(map[string]time.Duration, len(cfg.ProfileViewTimeoutSecondsByServer))
	for server, seconds := range cfg.ProfileViewTimeoutSecondsByServer {
		byServer[server] = time.Duration(seconds) * time.Second
	}
	return harukiSekaiAPIClient.Options{
		ProfileViewTimeout:         time.Duration(cfg.ProfileViewTimeoutSeconds) * time.Second,
		ProfileViewTimeoutByServer: byServer,
		VerifyTimeout:              time.Duration(cfg.VerifyTimeoutSeconds) * time.Second,
		ProfileCacheTTL:            time.Duration(cfg.ProfileCacheTTLSeconds) * time.Second,
		BackupEndpoint:             cfg.BackupEndpoint,
	}
}
