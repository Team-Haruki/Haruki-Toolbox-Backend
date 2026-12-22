package bootstrap

import (
	"context"
	"database/sql"
	json "encoding/json/v2"
	"runtime"
	"sync"
	"time"

	uploadModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/upload"
	handler "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/database/gamedata"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/perfstats"

	"github.com/redis/go-redis/v9"
)

const (
	// statsInterval keeps a trace of every day at little cost. Profiling samples
	// more often.
	statsInterval            = 5 * time.Minute
	defaultProfilingInterval = 15 * time.Second
)

// sqlPoolSource pairs a labeled name with a *sql.DB so the sampler can log each
// pool's database/sql stats. The Ent client does not re-expose the underlying
// *sql.DB, so bootstrap retains the handles returned by openTunedSQLDB.
type sqlPoolSource struct {
	name string
	db   *sql.DB
}

// statsSources is where the runtime figures come from. Every figure is a count,
// a size or a time; none names a user, an account or a request.
type statsSources struct {
	sqlPools     []sqlPoolSource
	gameDataPool *gamedata.Pool
	redis        *redis.Client
	uploadFanout *handler.Fanout
	tasks        *harukiBackground.TaskGroup
}

func newStatsSources(resources *applicationResources, uploadFanout *handler.Fanout, tasks *harukiBackground.TaskGroup) statsSources {
	return statsSources{
		sqlPools: []sqlPoolSource{
			{name: "toolbox", db: resources.toolboxSQLDB},
			{name: "hydra-locks", db: resources.hydraGrantLocks},
			{name: "bot", db: resources.botSQLDB},
			{name: "idp", db: resources.identitySQLDB},
		},
		gameDataPool: resources.gameDataPool,
		redis:        resources.redisClient.Redis,
		uploadFanout: uploadFanout,
		tasks:        tasks,
	}
}

func samplerInterval(profiling bool, seconds int) time.Duration {
	switch {
	case !profiling:
		return statsInterval
	case seconds <= 0:
		return defaultProfilingInterval
	}
	return time.Duration(seconds) * time.Second
}

// startStatsSampler periodically logs the pool, upload, task and Go runtime/GC
// stats. It mirrors the afdian scheduler's lifecycle: cancel ctx then call the
// returned wait before closing the DB handles it samples, so it never touches a
// closed pool.
func startStatsSampler(ctx context.Context, interval time.Duration, sources statsSources, logger *harukiLogger.Logger) func() {
	logger.Infof("stats sampler started with interval %s", interval)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		var mem runtime.MemStats
		var lastNumGC uint32
		var lastPauseTotal uint64
		for {
			select {
			case <-ctx.Done():
				logger.Infof("stats sampler stopped")
				return
			case <-ticker.C:
				harukiBackground.Guard("stats sampler", func() {
					sampleStats(sources, logger, &mem, &lastNumGC, &lastPauseTotal)
				})
			}
		}
	}()
	return wg.Wait
}

func sampleStats(sources statsSources, logger *harukiLogger.Logger, mem *runtime.MemStats, lastNumGC *uint32, lastPauseTotal *uint64) {
	for _, p := range sources.sqlPools {
		if p.db == nil {
			continue
		}
		st := p.db.Stats()
		logger.Infof("pg pool[%s]: open=%d/%d inUse=%d idle=%d waitCount=%d waitDuration=%s maxIdleClosed=%d maxLifetimeClosed=%d",
			p.name, st.OpenConnections, st.MaxOpenConnections, st.InUse, st.Idle,
			st.WaitCount, st.WaitDuration.Round(time.Millisecond), st.MaxIdleTimeClosed, st.MaxLifetimeClosed)
	}

	if gameDataPool := sources.gameDataPool; gameDataPool != nil && gameDataPool.Pool != nil {
		st := gameDataPool.Stat()
		logger.Infof("pgx pool[gamedata]: total=%d/%d acquired=%d idle=%d acquireCount=%d acquireDuration=%s emptyAcquireCount=%d canceledAcquireCount=%d", st.TotalConns(), st.MaxConns(), st.AcquiredConns(), st.IdleConns(), st.AcquireCount(), st.AcquireDuration(), st.EmptyAcquireCount(), st.CanceledAcquireCount())
	}
	if sources.redis != nil {
		st := sources.redis.PoolStats()
		logger.Infof("redis pool: total=%d/%d idle=%d hits=%d misses=%d waitCount=%d waitDuration=%s timeouts=%d stale=%d",
			st.TotalConns, sources.redis.Options().PoolSize, st.IdleConns, st.Hits, st.Misses,
			st.WaitCount, time.Duration(st.WaitDurationNs).Round(time.Millisecond), st.Timeouts, st.StaleConns)
	}
	places := uploadModule.Places()
	logger.Infof("uploads: running=%d/%d waiting=%d", places.Running, places.Max, places.Waiting)
	logger.Infof("background tasks: active=%d critical=%d", sources.tasks.Active(), sources.tasks.CriticalSections())
	stages, _ := json.Marshal(perfstats.Snapshot())
	fanout, _ := json.Marshal(sources.uploadFanout.Stats())
	logger.Infof("performance stages_cumulative=%s fanout=%s", stages, fanout)

	runtime.ReadMemStats(mem)
	gcDelta := mem.NumGC - *lastNumGC
	pauseDelta := mem.PauseTotalNs - *lastPauseTotal
	*lastNumGC = mem.NumGC
	*lastPauseTotal = mem.PauseTotalNs
	var meanPause time.Duration
	if gcDelta > 0 {
		meanPause = time.Duration(pauseDelta / uint64(gcDelta))
	}
	logger.Infof("runtime: goroutines=%d heapInUse=%dMiB heapObjects=%d gcCycles=%d meanGCPause=%s nextGC=%dMiB",
		runtime.NumGoroutine(), mem.HeapInuse/(1024*1024), mem.HeapObjects,
		gcDelta, meanPause.Round(time.Microsecond), mem.NextGC/(1024*1024))
}
