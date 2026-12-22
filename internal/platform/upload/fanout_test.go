package upload

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
)

func waitLane(t *testing.T, l *fanoutLane, what string, reached func(LaneStats) bool) LaneStats {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		st := l.snapshot()
		if reached(st) {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("lane never got to %s: %+v", what, st)
		}
		time.Sleep(time.Millisecond)
	}
}

// heldPushes are pushes that run until the test lets them go.
type heldPushes struct {
	mu        sync.Mutex
	started   []string
	discarded []string
	leave     map[string]chan struct{}
}

func (h *heldPushes) push(name string, bytes int64) *push {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.leave == nil {
		h.leave = map[string]chan struct{}{}
	}
	leave := make(chan struct{})
	h.leave[name] = leave
	return &push{
		logger: testLogger(), about: "server=jp dataType=suite", holds: bytes, needs: bytes,
		run: func(func(int64)) {
			h.mu.Lock()
			h.started = append(h.started, name)
			h.mu.Unlock()
			<-leave
		},
		discard: func() {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.discarded = append(h.discarded, name)
		},
	}
}

func (h *heldPushes) let(names ...string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, name := range names {
		close(h.leave[name])
	}
}

func (h *heldPushes) lists() (started, discarded []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.started), slices.Clone(h.discarded)
}

func TestFanoutLaneRunsInOrderAndOversizedPushesAlone(t *testing.T) {
	lane := &fanoutLane{name: "test", limits: laneLimits{running: 2, runningBytes: 10, waiting: 10, waitingBytes: 100}}
	var pushes heldPushes
	lane.add(pushes.push("first", 6))
	lane.add(pushes.push("oversized", 20))
	lane.add(pushes.push("small", 1))
	if st := lane.snapshot(); st.Active != 1 || st.Waiting != 2 || st.WaitingBytes != 21 {
		t.Fatalf("lane = %+v, want the small push behind the oversized one", st)
	}
	pushes.let("first")
	st := waitLane(t, lane, "the oversized push", func(st LaneStats) bool { return st.Completed == 1 })
	if st.Active != 1 || st.ActiveBytes != 20 || st.Waiting != 1 {
		t.Fatalf("oversized push does not run alone: %+v", st)
	}
	pushes.let("oversized", "small")
	st = waitLane(t, lane, "idle", func(st LaneStats) bool { return st.Completed == 3 })
	if st.Active != 0 || st.ActiveBytes != 0 || st.Waiting != 0 || st.WaitingBytes != 0 || st.Dropped != 0 || st.PeakActive != 1 {
		t.Fatalf("lane leaked: %+v", st)
	}
	if started, _ := pushes.lists(); !slices.Equal(started, []string{"first", "oversized", "small"}) {
		t.Fatalf("order = %v", started)
	}
}

// At the limit the push that has waited longest goes, never one that runs. What
// it held is given back, and the drop is counted and logged.
func TestFanoutLaneDropsTheOldestWaitingPush(t *testing.T) {
	var logs lockedBuffer
	add := func(lane *fanoutLane, p *push) {
		p.logger = harukiLogger.NewLogger("lane", "DEBUG", &logs)
		lane.add(p)
	}
	for _, tc := range []struct {
		name   string
		limits laneLimits
	}{
		{"by number", laneLimits{running: 1, runningBytes: 100, waiting: 2, waitingBytes: 1000}},
		{"by bytes", laneLimits{running: 1, runningBytes: 100, waiting: 10, waitingBytes: 25}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lane := &fanoutLane{name: "test", limits: tc.limits}
			var pushes heldPushes
			for _, name := range []string{"running", "a", "b", "c", "d"} {
				add(lane, pushes.push(name, 10))
			}
			if _, discarded := pushes.lists(); !slices.Equal(discarded, []string{"a", "b"}) {
				t.Fatalf("dropped %v, want the two oldest that had not started", discarded)
			}
			st := lane.snapshot()
			if st.Active != 1 || st.Waiting != 2 || st.WaitingBytes != 20 || st.Dropped != 2 {
				t.Fatalf("lane = %+v", st)
			}
			// A push over the whole limit waits alone instead of being refused.
			add(lane, pushes.push("large", 500))
			if tc.limits.waiting > 2 {
				if _, discarded := pushes.lists(); !slices.Equal(discarded, []string{"a", "b", "c", "d"}) {
					t.Fatalf("dropped %v", discarded)
				}
			}
			pushes.let("running", "a", "b", "c", "d", "large")
			st = waitLane(t, lane, "idle", func(st LaneStats) bool { return st.Completed+st.Dropped == 6 })
			started, discarded := pushes.lists()
			if len(started) != int(st.Completed) || len(discarded) != int(st.Dropped) || started[0] != "running" || started[len(started)-1] != "large" {
				t.Fatalf("started %v, dropped %v, lane %+v", started, discarded, st)
			}
		})
	}
	if got := logs.String(); !strings.Contains(got, "Dropped the test push of a stored upload before it started: too many pushes are waiting (server=jp dataType=suite waited=") {
		t.Fatalf("log = %s", got)
	}
}

// One user cannot push the others out of a full lane: whoever has more than a
// quarter of the room is dropped first, oldest push first.
func TestFanoutLaneMakesRoomAtTheExpenseOfWhoHasTheMost(t *testing.T) {
	names := func(prefix string, n int) (list []string) {
		for i := range n {
			list = append(list, prefix+strconv.Itoa(i))
		}
		return list
	}
	const mib = 1 << 20
	for _, tc := range []struct {
		name        string
		lane        *fanoutLane
		others      int
		otherBytes  int64
		large       int
		largeBytes  int64
		wantDropped []string
	}{
		{"one large push", NewFanout().sync, 50, mib, 1, 63 * mib, []string{"large0"}},
		{"several of one user", NewFanout().sync, 40, mib, 5, 10 * mib, []string{"large0", "large1", "large2"}},
		{"many small ones", NewFanout().webhook, 300, 0, 215, 0, names("large", 3)},
		{"nobody has too much", NewFanout().sync, 60, mib, 1, 6 * mib, []string{"other0", "other1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.lane.limits.running = 1
			var pushes heldPushes
			add := func(name, owner string, bytes int64) {
				p := pushes.push(name, bytes)
				p.owner = owner
				tc.lane.add(p)
			}
			add("running", "", 0)
			for i, name := range names("other", tc.others) {
				add(name, "user"+strconv.Itoa(i), tc.otherBytes)
			}
			for _, name := range names("large", tc.large) {
				add(name, "somebody", tc.largeBytes)
			}
			if _, discarded := pushes.lists(); !slices.Equal(discarded, tc.wantDropped) {
				t.Errorf("dropped %v, want %v", discarded, tc.wantDropped)
			}
			if st := tc.lane.snapshot(); st.Waiting != tc.others+tc.large-len(tc.wantDropped) || st.WaitingBytes > tc.lane.limits.waitingBytes {
				t.Errorf("lane = %+v", st)
			}
			tc.lane.close()
			pushes.let("running")
			waitLane(t, tc.lane, "idle", func(st LaneStats) bool { return st.Active == 0 })
		})
	}
}

// A push reserves what it may come to hold, and gives the rest back as soon as
// it knows better.
func TestFanoutLaneCorrectsWhatAPushHolds(t *testing.T) {
	lane := &fanoutLane{name: "test", limits: laneLimits{running: 2, runningBytes: 100, waiting: 10, waitingBytes: 100}}
	var pushes heldPushes
	encoded := make(chan struct{})
	first := pushes.push("first", 20)
	hold := first.run
	first.needs = 80
	first.run = func(resize func(int64)) {
		<-encoded
		resize(30)
		hold(nil)
	}
	lane.add(first)
	second := pushes.push("second", 20)
	second.needs = 60
	lane.add(second)
	if st := lane.snapshot(); st.Active != 1 || st.ActiveBytes != 80 || st.Waiting != 1 {
		t.Fatalf("lane = %+v, want the second push to wait for the reservation", st)
	}
	close(encoded)
	st := waitLane(t, lane, "two running", func(st LaneStats) bool { return st.Active == 2 })
	if st.ActiveBytes != 90 {
		t.Fatalf("lane = %+v", st)
	}
	pushes.let("first", "second")
	if st := waitLane(t, lane, "idle", func(st LaneStats) bool { return st.Completed == 2 }); st.ActiveBytes != 0 {
		t.Fatalf("lane = %+v", st)
	}
}

// A shutdown gives waiting pushes their turn while it drains, also after the
// task group was sealed. What has not started when it gives up is dropped.
func TestFanoutDuringAShutdown(t *testing.T) {
	group := background.NewTaskGroup(func(name string, recovered any) { t.Errorf("task %s panicked: %v", name, recovered) })
	fanout := NewFanout()
	fanout.sync.limits.running = 1
	var pushes heldPushes
	for _, name := range []string{"first", "second", "third", "fourth"} {
		p := pushes.push(name, 1)
		p.runner = group
		fanout.sync.add(p)
	}
	sealed, cancel := context.WithCancel(t.Context())
	cancel()
	if err := group.Shutdown(sealed); !errors.Is(err, context.Canceled) {
		t.Fatalf("Shutdown = %v", err)
	}
	pushes.let("first")
	waitLane(t, fanout.sync, "the second push", func(st LaneStats) bool { return st.Completed == 1 })
	if started, _ := pushes.lists(); !slices.Contains(started, "second") {
		// Counted as running first, started a moment later.
		waitStarted(t, &pushes, "second")
	}
	if dropped := fanout.Close(); dropped != 2 {
		t.Fatalf("Close dropped %d pushes, want 2", dropped)
	}
	late := pushes.push("late", 1)
	late.runner = group
	fanout.sync.add(late)
	pushes.let("second")
	if err := group.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	started, discarded := pushes.lists()
	if !slices.Equal(started, []string{"first", "second"}) || !slices.Equal(discarded, []string{"third", "fourth", "late"}) {
		t.Fatalf("started %v, dropped %v", started, discarded)
	}
	if st := fanout.Stats().DataSync; st.Completed != 2 || st.Dropped != 3 || st.Active != 0 || st.Waiting != 0 || st.WaitingBytes != 0 {
		t.Fatalf("lane = %+v", st)
	}
	// Nothing runs any more, so the group is done with follow-ups too.
	refused := NewFanout()
	p := pushes.push("refused", 1)
	p.runner = group
	refused.webhook.add(p)
	if st := refused.Stats().Webhook; st.Dropped != 1 || st.Active != 0 {
		t.Fatalf("lane = %+v", st)
	}
}

func waitStarted(t *testing.T, pushes *heldPushes, name string) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if started, _ := pushes.lists(); slices.Contains(started, name) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("push %s never started", name)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestFanoutLaneSurvivesAPanickingPush(t *testing.T) {
	group := background.NewTaskGroup(func(string, any) {})
	lane := &fanoutLane{name: "test", limits: laneLimits{running: 1, waiting: 10}}
	done := make(chan struct{})
	lane.add(&push{runner: group, run: func(func(int64)) { panic("boom") }})
	lane.add(&push{runner: group, run: func(func(int64)) { close(done) }})
	<-done
	if err := group.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	if st := lane.snapshot(); st.Active != 0 || st.Completed != 2 {
		t.Fatalf("lane = %+v", st)
	}
}

func TestFanoutLaneKeepsPayloadsWithinItsLimits(t *testing.T) {
	limits := laneLimits{running: 4, runningBytes: 8 << 20, waiting: 100, waitingBytes: 100 << 20}
	lane := &fanoutLane{name: "test", limits: limits}
	const count, size = 24, 3 << 20
	for i := range count {
		payload := bytes.Repeat([]byte{byte(i)}, size)
		lane.add(&push{holds: size, needs: size, run: func(func(int64)) {
			if !bytes.Equal(payload, bytes.Repeat([]byte{byte(i)}, size)) {
				t.Error("payload changed")
			}
		}})
	}
	st := waitLane(t, lane, "idle", func(st LaneStats) bool { return st.Completed == count })
	if st.Dropped != 0 || st.PeakActive > 2 || st.PeakActiveBytes > limits.runningBytes || st.ActiveBytes != 0 {
		t.Fatalf("lane = %+v", st)
	}
}
