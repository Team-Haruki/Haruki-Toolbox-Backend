// Package fairslots shares a fixed number of places for expensive work between
// callers, so that a busy one waits for its own work and not everybody else.
package fairslots

import (
	"cmp"
	"context"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"
)

// Share is what one caller, or one group of callers, may use of a Gate.
type Share struct {
	Name    string
	Running int
	// Waiting is how many may be in line. Zero sets no limit of its own, which
	// is right for a group: whoever fills up the line of a group turns away
	// everybody else in it.
	Waiting int
}

// Gate admits up to a fixed number of operations at a time, and keeps a line of
// others. Two rules make it hard to lock somebody out by asking for much:
//
//   - A free place goes to the share that got one longest ago, not to the
//     request that came first. A caller waits for one turn of each of the
//     others, however many requests they have in line. Whoever has to give up
//     before that keeps the turn for the next try.
//   - When the line is full, the share with the most requests in it makes room
//     for one that has fewer.
type Gate struct {
	running, waiting int

	mu     sync.Mutex
	active int
	// clock counts turns.
	clock   uint64
	queue   []*waiter
	perName map[string]*usage
}

// maxNames is how many shares a gate knows before it forgets those that are not
// in use.
const maxNames = 1024

// usage is what a share has at the moment. It is forgotten with the end of its
// last work, but kept when a request gave up, for the sake of the turn.
type usage struct {
	name             string
	running, waiting int
	// staying is how many wait in Wait. They count for no limit.
	staying int
	// turn is when the share last got a place, or else when it came.
	turn uint64
}

type claim struct {
	limit Share
	use   *usage
}

type waiter struct {
	// claims go from the widest group to the caller.
	claims []claim
	// called is closed when the waiter got a place or was sent away.
	called   chan struct{}
	admitted bool
	// stays marks a waiter of Wait.
	stays bool
}

// New returns a Gate for running operations at a time and up to waiting ones in
// line for them.
func New(running, waiting int) *Gate {
	return &Gate{running: running, waiting: waiting, perName: make(map[string]*usage)}
}

// Acquire takes a place for work that counts towards shares, all of which must
// have room. Name them from the widest group to the caller itself, each with a
// name of its own. Acquire waits at most patience and reports false when it got
// no place, which can be at once. queued tells whether it had to wait. release
// gives the place back and may be called more than once.
func (g *Gate) Acquire(ctx context.Context, patience time.Duration, shares ...Share) (release func(), queued, ok bool) {
	g.mu.Lock()
	w := g.newWaiter(shares)
	if g.fits(w) {
		g.start(w)
		g.mu.Unlock()
		return g.releaser(w), false, true
	}
	if patience <= 0 || !g.lineUp(w) {
		g.limitNames()
		g.mu.Unlock()
		return nil, false, false
	}
	g.mu.Unlock()

	ctx, cancel := context.WithTimeout(ctx, patience)
	defer cancel()
	release, ok = g.await(ctx, w)
	return release, true, ok
}

// Wait is Acquire for work that nobody can ask for again. It waits until ctx
// ends: no limit of the line turns it away and nobody takes its position. The
// caller has to bound how many wait like this.
func (g *Gate) Wait(ctx context.Context, shares ...Share) (release func(), ok bool) {
	g.mu.Lock()
	w := g.newWaiter(shares)
	if g.fits(w) {
		g.start(w)
		g.mu.Unlock()
		return g.releaser(w), true
	}
	w.stays = true
	g.lineUp(w)
	g.mu.Unlock()
	return g.await(ctx, w)
}

// await waits for the place of w, which is in line.
func (g *Gate) await(ctx context.Context, w *waiter) (release func(), ok bool) {
	select {
	case <-w.called:
	case <-ctx.Done():
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if w.admitted {
		return g.releaser(w), true
	}
	g.leaveLine(w)
	g.limitNames()
	return nil, false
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

// The methods below need mu.

func (g *Gate) newWaiter(shares []Share) *waiter {
	w := &waiter{claims: make([]claim, len(shares)), called: make(chan struct{})}
	for i, s := range shares {
		u := g.perName[s.Name]
		if u == nil {
			g.clock++
			// The name often aliases a request buffer that is reused before the
			// last user of the entry is done.
			u = &usage{name: strings.Clone(s.Name), turn: g.clock}
			g.perName[u.name] = u
		}
		w.claims[i] = claim{s, u}
	}
	return w
}

// limitNames forgets all shares that are not in use once there are too many.
// That costs them the turn and nothing else.
func (g *Gate) limitNames() {
	if len(g.perName) > maxNames {
		maps.DeleteFunc(g.perName, func(_ string, u *usage) bool { return u.unused() })
	}
}

func (u *usage) unused() bool { return u.running == 0 && u.waiting == 0 && u.staying == 0 }

func (g *Gate) fits(w *waiter) bool {
	return g.active < g.running && !slices.ContainsFunc(w.claims, func(c claim) bool { return c.use.running >= c.limit.Running })
}

func (g *Gate) start(w *waiter) {
	g.active++
	g.clock++
	for _, c := range w.claims {
		c.use.running++
		c.use.turn = g.clock
	}
}

func (g *Gate) releaser(w *waiter) func() {
	return sync.OnceFunc(func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.active--
		for _, c := range w.claims {
			if c.use.running--; c.use.unused() {
				delete(g.perName, c.use.name)
			}
		}
		for next := g.next(); next != nil; next = g.next() {
			g.start(next)
			next.admitted = true
			g.leaveLine(next)
		}
	})
}

// next picks who gets a free place: the group whose turn was longest ago, in it
// the caller whose turn was longest ago, and of that caller the first request.
func (g *Gate) next() (next *waiter) {
	for _, w := range g.queue {
		if g.fits(w) && (next == nil || w.compare(next, func(u *usage) uint64 { return u.turn }) < 0) {
			next = w
		}
	}
	return next
}

// lineUp puts w at the end of the line, or reports false when there is no room.
func (g *Gate) lineUp(w *waiter) bool {
	if w.stays {
		g.queue = append(g.queue, w)
		for _, c := range w.claims {
			c.use.staying++
		}
		return true
	}
	if slices.ContainsFunc(w.claims, func(c claim) bool { return c.limit.Waiting > 0 && c.use.waiting >= c.limit.Waiting }) {
		return false
	}
	g.queue = append(g.queue, w)
	for _, c := range w.claims {
		c.use.waiting++
	}
	inLine := 0
	for _, other := range g.queue {
		if !other.stays {
			inLine++
		}
	}
	if inLine <= g.waiting {
		return true
	}
	// One too many: the last request of whoever has the most in line goes, or
	// the new one.
	surplus := w
	for _, other := range g.queue {
		if !other.stays && other.crowdsOut(w) && (surplus == w || other.compare(surplus, func(u *usage) uint64 { return uint64(u.waiting) }) >= 0) {
			surplus = other
		}
	}
	g.leaveLine(surplus)
	return surplus != w
}

// leaveLine takes w out of the line, if it is still there, and tells it.
func (g *Gate) leaveLine(w *waiter) {
	i := slices.Index(g.queue, w)
	if i < 0 {
		return
	}
	g.queue = slices.Delete(g.queue, i, i+1)
	for _, c := range w.claims {
		if w.stays {
			c.use.staying--
		} else {
			c.use.waiting--
		}
	}
	close(w.called)
}

// crowdsOut reports whether w has to make room for newcomer, which is in line
// already: where the two part ways, the share of w has more requests in line.
func (w *waiter) crowdsOut(newcomer *waiter) bool {
	for i := range min(len(w.claims), len(newcomer.claims)) {
		if mine, other := w.claims[i].use, newcomer.claims[i].use; mine != other {
			return mine.waiting > other.waiting
		}
	}
	return false
}

func (w *waiter) compare(other *waiter, by func(*usage) uint64) int {
	return slices.CompareFunc(w.claims, other.claims, func(a, b claim) int { return cmp.Compare(by(a.use), by(b.use)) })
}

// AddressName names the share of a client address. An IPv6 client usually has a
// /64 to itself, so all of it counts as one address.
func AddressName(address string) string {
	ip, err := netip.ParseAddr(address)
	if err != nil {
		return address
	}
	ip = ip.Unmap()
	if ip.Is4() {
		return ip.String()
	}
	prefix, _ := ip.WithZone("").Prefix(64)
	return prefix.String()
}
