package bootstrap

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"net/http/pprof"
	"runtime"
	"strconv"
	"sync"
	"time"

	uploadModule "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/modules/upload"
	platformRuntimeConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/perfstats"
	harukiVersion "github.com/Team-Haruki/Haruki-Toolbox-Backend/version"
)

// diagnosticsSwitchInterval is the longest time until a change of the runtime
// setting diagnosticsEnabled takes effect.
const diagnosticsSwitchInterval = 10 * time.Second

// diagnostics serves pprof and /debug/vars while the runtime setting is on. It
// has no access check of its own, so it listens on 127.0.0.1 and nowhere else.
type diagnostics struct {
	address string
	handler http.Handler
	config  *platformRuntimeConfig.Service
	logger  *harukiLogger.Logger

	server  *http.Server
	serving sync.WaitGroup
	// failed keeps a port that stays in use from being logged at every attempt.
	failed bool
}

func newDiagnostics(port int, config *platformRuntimeConfig.Service, sources statsSources, logger *harukiLogger.Logger) *diagnostics {
	return &diagnostics{
		address: net.JoinHostPort("127.0.0.1", strconv.Itoa(port)),
		handler: newDiagnosticsHandler(sources),
		config:  config,
		logger:  logger,
	}
}

// start follows the runtime setting until ctx ends. It then closes the listener,
// without waiting for a profile that is being taken.
func (d *diagnostics) start(ctx context.Context) (wait func()) {
	var wg sync.WaitGroup
	wg.Go(func() {
		defer d.close()
		ticker := time.NewTicker(diagnosticsSwitchInterval)
		defer ticker.Stop()
		for {
			harukiBackground.Guard("diagnostics listener", func() { d.follow(ctx) })
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
	return wg.Wait
}

func (d *diagnostics) follow(ctx context.Context) {
	// While the settings cannot be read, Current returns the last known ones. So the
	// listener stays open when the database is in trouble.
	snapshot, _ := d.config.Current(ctx)
	if snapshot.DiagnosticsSwitchOn() {
		d.open()
	} else {
		d.close()
	}
}

func (d *diagnostics) open() {
	if d.server != nil {
		return
	}
	listener, err := net.Listen("tcp4", d.address)
	if err != nil {
		if !d.failed {
			d.logger.Errorf("diagnostics are enabled, but the listener does not open; trying again: %v", err)
		}
		d.failed = true
		return
	}
	d.failed = false
	// A profile takes as long as its request asks for, so writing has no limit.
	server := &http.Server{Handler: d.handler, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute}
	d.server = server
	d.logger.Warnf("diagnostics listener open on %s", listener.Addr())
	d.serving.Go(func() {
		harukiBackground.Guard("diagnostics server", func() {
			if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
				d.logger.Errorf("diagnostics listener failed: %v", err)
			}
		})
	})
}

func (d *diagnostics) close() {
	d.failed = false
	if d.server == nil {
		return
	}
	_ = d.server.Close()
	d.serving.Wait()
	d.server = nil
	d.logger.Infof("diagnostics listener closed")
}

// newDiagnosticsHandler leaves out the command line, which pprof and expvar
// offer as well: arguments may hold secrets.
func newDiagnosticsHandler(sources statsSources) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
	mux.HandleFunc("/debug/vars", func(w http.ResponseWriter, _ *http.Request) {
		body, err := json.Marshal(diagnosticsVars(sources), durationsAsNanoseconds)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write(body)
	})
	return mux
}

var durationsAsNanoseconds = json.WithMarshalers(json.MarshalFunc(func(d time.Duration) ([]byte, error) {
	return strconv.AppendInt(nil, int64(d), 10), nil
}))

// diagnosticsVars returns the figures of the stats sampler, read now and in full.
func diagnosticsVars(sources statsSources) map[string]any {
	pools := map[string]any{}
	for _, p := range sources.sqlPools {
		if p.db != nil {
			pools[p.name] = p.db.Stats()
		}
	}
	if gameDataPool := sources.gameDataPool; gameDataPool != nil && gameDataPool.Pool != nil {
		st := gameDataPool.Stat()
		pools["gamedata"] = map[string]any{
			"TotalConns": st.TotalConns(), "MaxConns": st.MaxConns(), "AcquiredConns": st.AcquiredConns(), "IdleConns": st.IdleConns(),
			"AcquireCount": st.AcquireCount(), "AcquireDuration": st.AcquireDuration(),
			"EmptyAcquireCount": st.EmptyAcquireCount(), "CanceledAcquireCount": st.CanceledAcquireCount(),
		}
	}
	if sources.redis != nil {
		pools["redis"] = sources.redis.PoolStats()
	}
	var mem runtime.MemStats
	runtime.ReadMemStats(&mem)
	return map[string]any{
		"version":    harukiVersion.Version,
		"goroutines": runtime.NumGoroutine(),
		"memstats":   mem,
		"pools":      pools,
		"uploads":    uploadModule.Places(),
		"tasks":      map[string]int{"active": sources.tasks.Active(), "critical": sources.tasks.CriticalSections()},
		"fanout":     sources.uploadFanout.Stats(),
		"stages":     perfstats.Snapshot(),
	}
}
