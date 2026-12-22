package bootstrap

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	handler "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/upload"
	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/redis/go-redis/v9"
)

func TestSamplerIntervalWithAndWithoutProfiling(t *testing.T) {
	for _, tc := range []struct {
		profiling bool
		seconds   int
		want      time.Duration
	}{
		{false, 0, statsInterval},
		{false, 30, statsInterval},
		{true, 30, 30 * time.Second},
		{true, 0, defaultProfilingInterval},
	} {
		if got := samplerInterval(tc.profiling, tc.seconds); got != tc.want {
			t.Errorf("profiling=%t with %d seconds samples every %s, want %s", tc.profiling, tc.seconds, got, tc.want)
		}
	}
}

// testStatsSources has a pool with a limit of seven, one running task and one
// open critical section.
func testStatsSources(t *testing.T) statsSources {
	t.Helper()
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	mock.ExpectClose()
	db.SetMaxOpenConns(7)
	client := redis.NewClient(&redis.Options{Addr: "127.0.0.1:0", PoolSize: 3})
	tasks := harukiBackground.NewTaskGroup(nil)
	release := make(chan struct{})
	tasks.Go("test", func() { <-release })
	leave, _ := tasks.EnterCritical()
	t.Cleanup(func() {
		leave()
		close(release)
		_ = client.Close()
		_ = db.Close()
	})
	return statsSources{
		sqlPools:     []sqlPoolSource{{name: "toolbox", db: db}, {name: "bot"}},
		redis:        client,
		uploadFanout: handler.NewFanout(),
		tasks:        tasks,
	}
}

func TestStatsSamplerLogsEveryFigure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer
		ctx, cancel := context.WithCancel(t.Context())
		wait := startStatsSampler(ctx, statsInterval, testStatsSources(t), harukiLogger.NewLogger("Main", "INFO", &out))
		time.Sleep(statsInterval + time.Second)
		cancel()
		wait()
		for _, want := range []string{
			"pg pool[toolbox]: open=1/7 ", "redis pool: total=0/3 ", "uploads: running=0/10 waiting=0\n",
			"background tasks: active=1 critical=1\n", `"data_sync":`, "runtime: goroutines=",
		} {
			if strings.Count(out.String(), want) != 1 {
				t.Errorf("no single %q in\n%s", want, &out)
			}
		}
		if strings.Contains(out.String(), "pool[bot]") {
			t.Error("a database that is not configured has a line")
		}
	})
}
