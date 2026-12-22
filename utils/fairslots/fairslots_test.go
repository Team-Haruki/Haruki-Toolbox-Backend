package fairslots

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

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
		if g.Running() != 0 || len(g.queue) != 0 || len(g.perName) != 0 {
			t.Fatalf("left behind: %d running, %d waiting, %v", g.Running(), len(g.queue), g.perName)
		}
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
