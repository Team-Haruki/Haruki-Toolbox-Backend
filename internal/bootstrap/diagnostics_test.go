package bootstrap

import (
	"bytes"
	"context"
	json "encoding/json/v2"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	platformRuntimeConfig "github.com/Team-Haruki/Haruki-Toolbox-Backend/internal/platform/runtimeconfig"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

// switchStore holds the runtime settings of a test.
type switchStore struct {
	snapshot platformRuntimeConfig.Snapshot
	err      error
}

func (s *switchStore) Load(context.Context) (platformRuntimeConfig.Snapshot, bool, error) {
	return s.snapshot, s.err == nil, s.err
}

func (s *switchStore) Apply(context.Context, platformRuntimeConfig.Update, platformRuntimeConfig.Snapshot) (platformRuntimeConfig.Snapshot, error) {
	return s.snapshot, s.err
}

func newTestDiagnostics(t *testing.T) (*diagnostics, *switchStore, *bytes.Buffer) {
	t.Helper()
	free, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := free.Addr().(*net.TCPAddr).Port
	_ = free.Close()
	var out bytes.Buffer
	store := &switchStore{}
	d := newDiagnostics(port, platformRuntimeConfig.New(platformRuntimeConfig.Snapshot{}, store), testStatsSources(t), harukiLogger.NewLogger("Main", "INFO", &out))
	return d, store, &out
}

func getDiagnostics(d *diagnostics, path string) (status int, body string) {
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
	resp, err := client.Get("http://" + d.address + path)
	if err != nil {
		return 0, ""
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func TestDiagnosticsFollowTheRuntimeSetting(t *testing.T) {
	d, store, out := newTestDiagnostics(t)
	defer d.close()
	on, off := true, false
	for _, step := range []struct {
		name    string
		enabled *bool
		err     error
		open    bool
	}{
		{"by default", nil, nil, false},
		{"switched on", &on, nil, true},
		{"still on", &on, nil, true},
		{"on while the settings cannot be read", nil, errors.New("outage"), true},
		{"switched off", &off, nil, false},
		{"off while the settings cannot be read", nil, errors.New("outage"), false},
		{"on again", &on, nil, true},
	} {
		store.snapshot.DiagnosticsEnabled, store.err = step.enabled, step.err
		d.follow(t.Context())
		if status, _ := getDiagnostics(d, "/debug/vars"); (status == http.StatusOK) != step.open {
			t.Errorf("%s: /debug/vars answered %d", step.name, status)
		}
	}
	if opened := strings.Count(out.String(), "diagnostics listener open on 127.0.0.1:"); opened != 2 {
		t.Errorf("%d openings on loopback in the log, want 2:\n%s", opened, out)
	}
}

func TestDiagnosticsWaitForABusyPort(t *testing.T) {
	d, store, out := newTestDiagnostics(t)
	defer d.close()
	other, err := net.Listen("tcp4", d.address)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	on := true
	store.snapshot.DiagnosticsEnabled = &on
	for range 3 {
		d.follow(t.Context())
	}
	if failures := strings.Count(out.String(), "does not open"); failures != 1 {
		t.Errorf("a busy port is logged %d times", failures)
	}
	_ = other.Close()
	d.follow(t.Context())
	if status, _ := getDiagnostics(d, "/debug/vars"); status != http.StatusOK {
		t.Errorf("after the port became free /debug/vars answered %d", status)
	}
}

func TestDiagnosticsStopWhileAProfileIsTaken(t *testing.T) {
	d, store, _ := newTestDiagnostics(t)
	on := true
	store.snapshot.DiagnosticsEnabled = &on
	ctx, cancel := context.WithCancel(t.Context())
	wait := d.start(ctx)
	waitUntil := time.Now().Add(5 * time.Second)
	for status := 0; status != http.StatusOK; status, _ = getDiagnostics(d, "/debug/vars") {
		if time.Now().After(waitUntil) {
			t.Fatal("the listener does not open")
		}
		time.Sleep(10 * time.Millisecond)
	}
	trace := make(chan struct{})
	go func() {
		defer close(trace)
		_, _ = getDiagnostics(d, "/debug/pprof/trace?seconds=8")
	}()
	time.Sleep(100 * time.Millisecond)
	started := time.Now()
	cancel()
	wait()
	if took := time.Since(started); took > 2*time.Second {
		t.Errorf("stopping took %s", took)
	}
	<-trace
	if status, _ := getDiagnostics(d, "/debug/vars"); status != 0 {
		t.Errorf("after the stop /debug/vars answered %d", status)
	}
}

func TestDiagnosticsPages(t *testing.T) {
	d, store, _ := newTestDiagnostics(t)
	defer d.close()
	on := true
	store.snapshot.DiagnosticsEnabled = &on
	d.follow(t.Context())

	for path, want := range map[string]int{
		"/debug/pprof/":                  http.StatusOK,
		"/debug/pprof/heap":              http.StatusOK,
		"/debug/pprof/goroutine?debug=1": http.StatusOK,
		"/debug/pprof/symbol":            http.StatusOK,
		"/debug/pprof/cmdline":           http.StatusNotFound,
		"/":                              http.StatusNotFound,
	} {
		if status, _ := getDiagnostics(d, path); status != want {
			t.Errorf("%s answered %d, want %d", path, status, want)
		}
	}

	_, body := getDiagnostics(d, "/debug/vars")
	var vars struct {
		Pools   map[string]map[string]any `json:"pools"`
		Uploads map[string]int            `json:"uploads"`
		Tasks   map[string]int            `json:"tasks"`
		Fanout  map[string]any            `json:"fanout"`
	}
	var all map[string]any
	if err := errors.Join(json.Unmarshal([]byte(body), &vars), json.Unmarshal([]byte(body), &all)); err != nil {
		t.Fatalf("%v in %s", err, body)
	}
	if got := slices.Sorted(maps.Keys(all)); !slices.Equal(got, []string{"fanout", "goroutines", "memstats", "pools", "stages", "tasks", "uploads", "version"}) {
		t.Errorf("figures %v", got)
	}
	if got := vars.Pools["toolbox"]["MaxOpenConnections"]; len(vars.Pools) != 2 || got != 7.0 || vars.Pools["redis"] == nil {
		t.Errorf("pools %v", vars.Pools)
	}
	if vars.Uploads["max"] != 10 || len(vars.Fanout) != 3 || !maps.Equal(vars.Tasks, map[string]int{"active": 1, "critical": 1}) {
		t.Errorf("uploads %v, fan-out %v, tasks %v", vars.Uploads, vars.Fanout, vars.Tasks)
	}
}
