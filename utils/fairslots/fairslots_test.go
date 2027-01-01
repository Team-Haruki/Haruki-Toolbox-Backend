package fairslots

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// line puts requests into the line of a gate whose only place is taken and
// notes in which order they get it, or that they were sent away.
type line struct {
	t        *testing.T
	g        *Gate
	wg       sync.WaitGroup
	mu       sync.Mutex
	served   []string
	sentAway []string
}

func newLine(t *testing.T, length int) (l *line, open func()) {
	l = &line{t: t, g: New(1, length)}
	open, _, ok := l.g.Acquire(t.Context(), 0, Share{Name: "holder", Running: 1})
	if !ok {
		t.Fatal("the gate is not empty")
	}
	return l, open
}

// ask sends one request after the other. The shares of "x/a" are x and x/a.
func (l *line) ask(names ...string) {
	for _, name := range names {
		group, _, _ := strings.Cut(name, "/")
		l.wg.Go(func() {
			release, _, ok := l.g.Acquire(l.t.Context(), time.Hour, Share{Name: group, Running: 1}, Share{Name: name, Running: 1})
			l.mu.Lock()
			if ok {
				l.served = append(l.served, name)
			} else {
				l.sentAway = append(l.sentAway, name)
			}
			l.mu.Unlock()
			if ok {
				time.Sleep(time.Millisecond)
				release()
			}
		})
		synctest.Wait()
	}
}

func (l *line) refused() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.sentAway)
}

// Groups take turns, and in a group its callers do. Who comes last waits for one
// turn of each of the others.
func TestPlacesGoRoundTheCallers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, open := newLine(t, 100)
		l.ask("x/a", "x/a", "x/a", "x/a", "x/b", "x/b", "x/b", "x/c", "y/d", "y/d")
		open()
		l.wg.Wait()
		if want := []string{"x/a", "y/d", "x/b", "y/d", "x/c", "x/a", "x/b", "x/a", "x/b", "x/a"}; !slices.Equal(l.served, want) {
			t.Fatalf("served %v\nwant   %v", l.served, want)
		}
		if checkUnused(t, l.g); len(l.g.perName) != 0 {
			t.Errorf("%d names are kept although nobody gave up", len(l.g.perName))
		}
	})
}

func TestAFullLineMakesRoomForThoseWithFewerInIt(t *testing.T) {
	for _, tc := range []struct {
		name         string
		inLine, then []string
		sentAway     []string
	}{
		{"the newest of the caller with the most", []string{"x/a", "x/a", "x/a", "x/b", "x/b"}, []string{"x/c"}, []string{"x/a"}},
		{"until everybody has as many", []string{"x/a", "x/a", "x/a", "x/a", "x/a"}, []string{"x/b", "x/b", "x/b"}, []string{"x/a", "x/a", "x/b"}},
		{"nobody for somebody who has as many", []string{"x/a", "x/b", "x/c", "x/d", "x/e"}, []string{"x/f", "x/a"}, []string{"x/f", "x/a"}},
		{"of the larger group first", []string{"y/a", "y/a", "x/b", "x/c", "x/d"}, []string{"z/e"}, []string{"x/d"}},
		{"in the group of the newcomer when that has its part", []string{"x/a", "x/a", "y/b", "y/c", "y/d"}, []string{"x/e"}, []string{"x/a"}},
		{"in the only group", []string{"x/a", "x/a", "x/b", "x/b", "x/c"}, []string{"x/d"}, []string{"x/b"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				l, open := newLine(t, len(tc.inLine))
				l.ask(tc.inLine...)
				l.ask(tc.then...)
				if got := l.refused(); !slices.Equal(got, tc.sentAway) || l.g.Waiting() != len(tc.inLine) {
					t.Errorf("sent away %v, want %v; %d wait", got, tc.sentAway, l.g.Waiting())
				}
				open()
				l.wg.Wait()
				if len(l.served) != len(tc.inLine) {
					t.Errorf("served %v", l.served)
				}
				checkUnused(t, l.g)
			})
		})
	}
}

// Random callers that come, wait, give up and leave, some of them in several
// groups. No limit is ever exceeded and nothing is left behind.
func TestLimitsHoldForAnyMix(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := New(4, 12)
		random := rand.New(rand.NewPCG(1, 2))
		var mu sync.Mutex
		running := map[string]int{}
		count := func(delta int, shares []Share) {
			mu.Lock()
			defer mu.Unlock()
			for _, s := range shares {
				if running[s.Name] += delta; running[s.Name] > s.Running {
					t.Errorf("%d of %q run", running[s.Name], s.Name)
				}
			}
		}
		var wg sync.WaitGroup
		served, refused := 0, 0
		for range 5000 {
			shares := []Share{
				{Name: "all", Running: 4},
				{Name: fmt.Sprintf("group %d", random.IntN(4)), Running: 2},
				{Name: fmt.Sprintf("caller %d", random.IntN(12)), Running: 1, Waiting: 3},
			}
			patience, work := time.Duration(random.IntN(20))*time.Millisecond, time.Duration(1+random.IntN(10))*time.Millisecond
			wg.Go(func() {
				release, _, ok := g.Acquire(t.Context(), patience, shares...)
				if ok {
					count(1, shares)
					time.Sleep(work)
					count(-1, shares)
					release()
				}
				mu.Lock()
				defer mu.Unlock()
				if ok {
					served++
				} else {
					refused++
				}
			})
			time.Sleep(time.Duration(random.IntN(3)) * time.Millisecond)
			if g.Waiting() > 12 {
				t.Fatalf("%d are in line", g.Waiting())
			}
		}
		wg.Wait()
		checkUnused(t, g)
		if served < 1000 || refused < 100 {
			t.Fatalf("%d served and %d refused say little", served, refused)
		}
	})
}

// A round of the others can take longer than anybody waits. Who comes back keeps
// the turn, instead of starting behind the others each time.
func TestWhoGivesUpKeepsTheTurn(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := New(1, 100)
		stop := make(chan struct{})
		var wg sync.WaitGroup
		for _, name := range []string{"a", "b", "c", "d", "e"} {
			for range 3 {
				wg.Go(func() {
					for {
						select {
						case <-stop:
							return
						default:
						}
						if release, _, ok := g.Acquire(t.Context(), time.Hour, Share{Name: name, Running: 1}); ok {
							time.Sleep(time.Second)
							release()
						}
					}
				})
			}
		}
		time.Sleep(10 * time.Second)
		for range 5 {
			served := false
			for range 3 {
				release, _, ok := g.Acquire(t.Context(), 2*time.Second, Share{Name: "patient", Running: 1})
				if ok {
					release()
					served = true
					break
				}
				time.Sleep(500 * time.Millisecond)
			}
			if !served {
				t.Error("three tries were not enough")
			}
		}
		close(stop)
		wg.Wait()
		checkUnused(t, g)
	})
}

// The turns of those who never come back do not pile up.
func TestAGateKnowsOnlySoManyNames(t *testing.T) {
	g := New(1, 1)
	release, _, _ := g.Acquire(t.Context(), 0, share("holder"))
	for i := range 10 * maxNames {
		if _, _, ok := g.Acquire(t.Context(), 0, share(fmt.Sprint(i))); ok {
			t.Fatal("the gate is not full")
		}
		if len(g.perName) > maxNames+1 {
			t.Fatalf("%d names", len(g.perName))
		}
	}
	if u := g.perName["holder"]; u == nil || u.running != 1 {
		t.Fatalf("a share in use was forgotten: %v", u)
	}
	release()
	checkUnused(t, g)
}

// checkUnused fails if anything of g is still in use.
func checkUnused(t *testing.T, g *Gate) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active != 0 || len(g.queue) != 0 {
		t.Errorf("left behind: %d running, %d waiting", g.active, len(g.queue))
	}
	for name, u := range g.perName {
		if !u.unused() {
			t.Errorf("left behind: %q %+v", name, *u)
		}
	}
}

func TestAddressName(t *testing.T) {
	for address, want := range map[string]string{
		"203.0.113.7":            "203.0.113.7",
		"::ffff:203.0.113.7":     "203.0.113.7",
		"2001:db8:1:2::1":        "2001:db8:1:2::/64",
		"2001:db8:1:2:ffff::9":   "2001:db8:1:2::/64",
		"2001:db8:1:3::1":        "2001:db8:1:3::/64",
		"fe80::1%en0":            "fe80::/64",
		"":                       "",
		"not an address, at all": "not an address, at all",
	} {
		if got := AddressName(address); got != want {
			t.Errorf("AddressName(%q) = %q, want %q", address, got, want)
		}
	}
}

func share(name string) Share { return Share{Name: name, Running: 2, Waiting: 2} }

func TestBusyCallerWaitsForItsOwnWork(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := New(4, 8)
		take := func(name string) func() {
			t.Helper()
			release, queued, ok := g.Acquire(t.Context(), time.Second, share(name))
			if !ok || queued {
				t.Fatalf("%s: admitted %v, queued %v", name, ok, queued)
			}
			return release
		}
		first := take("busy")
		defer take("busy")()

		// Its share is used up: two more wait, a third is refused at once.
		var wg sync.WaitGroup
		var waited [2]bool
		for i := range waited {
			wg.Go(func() {
				release, queued, ok := g.Acquire(t.Context(), time.Second, share("busy"))
				waited[i] = ok && queued
				if ok {
					release()
				}
			})
		}
		synctest.Wait()
		start := time.Now()
		if _, _, ok := g.Acquire(t.Context(), time.Second, share("busy")); ok || time.Since(start) != 0 {
			t.Fatal("a third one was let into the line")
		}
		// Somebody else passes the line of the busy caller.
		take("other")()
		first()
		first()
		wg.Wait()
		if waited != [2]bool{true, true} || time.Since(start) != 0 {
			t.Fatalf("waited = %v after %v", waited, time.Since(start))
		}
	})
}

func TestTotalsHoldAndNothingIsLeftBehind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := New(3, 4)
		names := []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}
		var releases []func()
		for _, name := range names[:3] {
			release, _, ok := g.Acquire(t.Context(), 0, share(name))
			if !ok {
				t.Fatalf("%s was refused", name)
			}
			releases = append(releases, release)
		}
		if _, _, ok := g.Acquire(t.Context(), 0, share("i")); ok {
			t.Fatal("a fourth one runs")
		}
		canceled, cancel := context.WithCancel(t.Context())
		var wg sync.WaitGroup
		results := make([]bool, len(names))
		for i, name := range names[3:7] {
			ctx := t.Context()
			if name == "d" {
				ctx = canceled
			}
			wg.Go(func() {
				release, _, ok := g.Acquire(ctx, time.Minute, share(name))
				results[i] = ok
				if ok {
					time.Sleep(time.Second)
					release()
				}
			})
			synctest.Wait()
		}
		if _, _, ok := g.Acquire(t.Context(), time.Minute, share("h")); ok {
			t.Fatal("the line is longer than its limit")
		}
		cancel()
		synctest.Wait()
		// The place in the line is free again, but nobody gives up a place to
		// run within the patience of this one.
		start := time.Now()
		if _, queued, ok := g.Acquire(t.Context(), 5*time.Second, share("h")); ok || !queued || time.Since(start) != 5*time.Second {
			t.Fatalf("admitted %v, queued %v after %v", ok, queued, time.Since(start))
		}
		for _, release := range releases {
			release()
		}
		synctest.Wait()
		if g.Running() != 3 {
			t.Fatalf("%d run, want the three that waited", g.Running())
		}
		wg.Wait()
		if results[0] || !results[1] || !results[2] || !results[3] {
			t.Fatalf("results = %v", results[:4])
		}
		checkUnused(t, g)
	})
}

// Work can belong to several shares, for example a surface and a caller.
func TestEveryShareHasToHaveRoom(t *testing.T) {
	g := New(4, 4)
	surface := Share{Name: "surface", Running: 3, Waiting: 4}
	for _, name := range []string{"a", "b", "c"} {
		release, _, ok := g.Acquire(t.Context(), 0, surface, share(name))
		if !ok {
			t.Fatalf("%s was refused", name)
		}
		defer release()
	}
	if _, _, ok := g.Acquire(t.Context(), 0, surface, share("d")); ok {
		t.Fatal("the surface took the place kept for the others")
	}
	release, _, ok := g.Acquire(t.Context(), 0, Share{Name: "another surface", Running: 3, Waiting: 4}, share("d"))
	if !ok {
		t.Fatal("the other surface found no place")
	}
	release()
}

// Work that cannot be asked for again keeps its position whatever the others do,
// and takes none of theirs.
func TestWaitIsNeverSentAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, open := newLine(t, 2)
		var wg sync.WaitGroup
		stayed := 0
		for range 3 {
			wg.Go(func() {
				if release, ok := l.g.Wait(t.Context(), Share{Name: "x", Running: 1, Waiting: 1}); ok {
					stayed++
					release()
				}
			})
			synctest.Wait()
		}
		l.ask("y/a", "z/b", "z/c")
		if got := l.refused(); !slices.Equal(got, []string{"z/c"}) || l.g.Waiting() != 5 {
			t.Errorf("sent away %v; %d wait", got, l.g.Waiting())
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		if _, ok := l.g.Wait(ctx, Share{Name: "x", Running: 1}); ok || time.Since(start) != time.Second {
			t.Errorf("admitted %v after %v, want the end of the context", ok, time.Since(start))
		}
		open()
		wg.Wait()
		l.wg.Wait()
		if stayed != 3 || len(l.served) != 2 {
			t.Errorf("%d of 3 stayed, served %v", stayed, l.served)
		}
		checkUnused(t, l.g)
	})
}
