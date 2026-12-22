// Package fairslots shares a fixed number of places for expensive work between
// callers, so that a busy one waits for its own work and not everybody else.
package fairslots

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
)

// Share is what one caller, or one group of callers, may use of a Gate. Work is
// admitted when every share it names has room. Choose names that only the
// caller itself can use up: a share named after a public client ID would let
// anybody lock out that client.
type Share struct {
	Name    string
	Running int
	Waiting int
}

// Gate admits up to a fixed number of operations at a time.
type Gate struct {
	running, waiting int

	mu      sync.Mutex
	active  int
	queue   []*waiter
	perName map[string]*usage
}

type usage struct{ running, waiting int }

type waiter struct {
	shares   []Share
	admitted chan struct{}
}

// New returns a Gate for running operations at a time and up to waiting ones in
// line for them.
func New(running, waiting int) *Gate {
	return &Gate{running: running, waiting: waiting, perName: make(map[string]*usage)}
}

// Acquire takes a place for work that counts towards shares, whose names must
// differ. It waits at most patience and reports false when it got none, at once
// when the line or a share of it is full. queued tells whether it had to wait.
// release gives the place back and may be called more than once.
func (g *Gate) Acquire(ctx context.Context, patience time.Duration, shares ...Share) (release func(), queued, ok bool) {
	g.mu.Lock()
	if g.fits(shares) {
		g.start(shares)
		g.mu.Unlock()
		return g.releaser(shares), false, true
	}
	if patience <= 0 || len(g.queue) >= g.waiting || slices.ContainsFunc(shares, func(s Share) bool {
		u := g.perName[s.Name]
		return u != nil && u.waiting >= s.Waiting || s.Waiting <= 0
	}) {
		g.mu.Unlock()
		return nil, false, false
	}
	w := &waiter{shares: slices.Clone(shares), admitted: make(chan struct{})}
	g.queue = append(g.queue, w)
	g.count(shares, 0, 1)
	g.mu.Unlock()

	timer := time.NewTimer(patience)
	defer timer.Stop()
	select {
	case <-w.admitted:
	case <-timer.C:
	case <-ctx.Done():
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if i := slices.Index(g.queue, w); i >= 0 {
		g.queue = slices.Delete(g.queue, i, i+1)
		g.count(shares, 0, -1)
		return nil, true, false
	}
	return g.releaser(shares), true, true
}

// Running reports the operations that hold a place.
func (g *Gate) Running() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

// Waiting reports the operations in line.
func (g *Gate) Waiting() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.queue)
}

func (g *Gate) releaser(shares []Share) func() {
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.active--
		g.count(shares, -1, 0)
		// In order of arrival, past those whose own share is still used up.
		g.queue = slices.DeleteFunc(g.queue, func(w *waiter) bool {
			if !g.fits(w.shares) {
				return false
			}
			g.count(w.shares, 0, -1)
			g.start(w.shares)
			close(w.admitted)
			return true
		})
	})
}

func (g *Gate) fits(shares []Share) bool {
	return g.active < g.running && !slices.ContainsFunc(shares, func(s Share) bool {
		u := g.perName[s.Name]
		return u != nil && u.running >= s.Running
	})
}

func (g *Gate) start(shares []Share) {
	g.active++
	g.count(shares, 1, 0)
}

func (g *Gate) count(shares []Share, running, waiting int) {
	for _, s := range shares {
		u := g.perName[s.Name]
		if u == nil {
			// Names often alias a request buffer that is reused before the last
			// user of the entry is done.
			u = &usage{}
			g.perName[strings.Clone(s.Name)] = u
		}
		u.running += running
		u.waiting += waiting
		if *u == (usage{}) {
			delete(g.perName, s.Name)
		}
	}
}
