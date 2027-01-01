package upload

import (
	"slices"
	"sync"
	"time"

	harukiBackground "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/background"
	harukiLogger "github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/logger"
	"github.com/Team-Haruki/Haruki-Toolbox-Backend/utils/perfstats"
)

// A stored upload is pushed on to data providers, webhooks and the birthday
// notifier in the background. The upload never waits for that: it is answered
// once its data is saved, however slow a receiver is.
//
// So a stored upload is not always pushed on. Each kind of push has a lane that
// runs a few at a time and keeps the rest waiting in order, within a limit of
// pushes and bytes. When a lane is full, the push that has waited longest is
// dropped to make room, and its receivers learn of the account again with its
// next upload. A user who has more than a quarter of the room makes room first,
// so that a few large uploads do not cost everybody else their pushes. A push
// that has started is never interrupted. Every drop is logged and counted
// (FanoutStats, stats sampler), and so is a data sync that found no room to decode
// a large document once more.
//
// The lanes are separate, so that slow webhook receivers do not hold up the
// data providers, and neither delays a birthday notification.
//
// A lane counts what its pushes hold: the copy of the upload and what is encoded
// from it, or the decoded document of a birthday party upload. A waiting push
// holds nothing else; the decoded document of any other upload is given back
// before the push is queued. A push larger than the limit runs, or waits, alone.
var (
	syncLaneLimits     = laneLimits{running: 4, runningBytes: 64 << 20, waiting: 256, waitingBytes: 64 << 20}
	birthdayLaneLimits = laneLimits{running: 4, runningBytes: 64 << 20, waiting: 64, waitingBytes: 64 << 20}
	// A webhook push holds no part of the upload, only what to look up.
	webhookLaneLimits = laneLimits{running: 16, waiting: 512}
)

type laneLimits struct {
	running      int
	runningBytes int64
	waiting      int
	waitingBytes int64
}

// Fanout runs what follows the stored uploads of a process.
type Fanout struct{ sync, birthday, webhook *fanoutLane }

func NewFanout() *Fanout {
	return &Fanout{
		sync:     &fanoutLane{name: "data-sync", limits: syncLaneLimits},
		birthday: &fanoutLane{name: "birthday-subscription", limits: birthdayLaneLimits},
		webhook:  &fanoutLane{name: "webhook", limits: webhookLaneLimits},
	}
}

var defaultFanout = NewFanout()

// FanoutStats counts pushes by lane.
type FanoutStats struct {
	DataSync LaneStats `json:"data_sync"`
	Birthday LaneStats `json:"birthday"`
	Webhook  LaneStats `json:"webhook"`
}

type LaneStats struct {
	Active           int    `json:"active"`
	ActiveBytes      int64  `json:"active_bytes"`
	Waiting          int    `json:"waiting"`
	WaitingBytes     int64  `json:"waiting_bytes"`
	OldestWaitMS     int64  `json:"oldest_wait_ms"`
	PeakActive       int    `json:"peak_active"`
	PeakActiveBytes  int64  `json:"peak_active_bytes"`
	PeakWaiting      int    `json:"peak_waiting"`
	PeakWaitingBytes int64  `json:"peak_waiting_bytes"`
	Completed        uint64 `json:"completed"`
	Dropped          uint64 `json:"dropped"`
	MaxActive        int    `json:"max_active"`
	MaxWaiting       int    `json:"max_waiting"`
}

func (f *Fanout) Stats() FanoutStats {
	return FanoutStats{DataSync: f.sync.snapshot(), Birthday: f.birthday.snapshot(), Webhook: f.webhook.snapshot()}
}

// Close drops every push that has not started and refuses new ones. The
// application calls it when the time for draining is over. It returns how many
// were dropped.
func (f *Fanout) Close() (dropped int) {
	for _, lane := range []*fanoutLane{f.sync, f.birthday, f.webhook} {
		dropped += lane.close()
	}
	return dropped
}

// push is one piece of work that follows an upload.
type push struct {
	runner harukiBackground.Runner
	logger *harukiLogger.Logger
	// about names the upload in the log line of a drop: its server and type.
	about string
	// owner is the user the push counts for, or the game account without one.
	owner string
	// holds is what the push holds while it waits, needs what it is expected to
	// hold once it runs; run corrects needs through resize.
	holds, needs int64
	run          func(resize func(bytes int64))
	// gaveUp is set by run when it left out a delivery for want of memory. The
	// push then counts as dropped.
	gaveUp bool
	// discard gives back what a dropped push held. It may be nil.
	discard func()

	queued time.Time
}

const (
	dropLaneFull = "too many pushes are waiting"
	dropShutdown = "the application is shutting down"
)

type fanoutLane struct {
	name   string
	limits laneLimits

	mu     sync.Mutex
	queue  []*push
	closed bool
	stats  LaneStats
}

// add queues p and returns at once. The push starts in this call if there is
// room for it, otherwise from the task of a push that has finished.
func (l *fanoutLane) add(p *push) {
	p.queued = time.Now()
	l.mu.Lock()
	if l.closed {
		l.stats.Dropped++
		l.mu.Unlock()
		l.drop(p, dropShutdown)
		return
	}
	l.queue = append(l.queue, p)
	l.stats.WaitingBytes += p.holds
	ready := l.takeReady()
	var dropped []*push
	for len(l.queue) > 1 && (len(l.queue) > l.limits.waiting || l.stats.WaitingBytes > l.limits.waitingBytes) {
		dropped = append(dropped, l.take(l.surplus()))
		l.stats.Dropped++
	}
	l.stats.PeakWaiting = max(l.stats.PeakWaiting, len(l.queue))
	l.stats.PeakWaitingBytes = max(l.stats.PeakWaitingBytes, l.stats.WaitingBytes)
	l.mu.Unlock()
	for _, p := range dropped {
		l.drop(p, dropLaneFull)
	}
	l.start(ready)
}

// take removes a push from the queue. The caller holds mu.
func (l *fanoutLane) take(i int) *push {
	p := l.queue[i]
	l.queue = slices.Delete(l.queue, i, i+1)
	l.stats.WaitingBytes -= p.holds
	return p
}

// surplus picks the push that makes room in a full lane: the oldest one of those
// who have more than a quarter of the room, or else the oldest one of all. The
// caller holds mu.
func (l *fanoutLane) surplus() int {
	type part struct {
		pushes int
		bytes  int64
	}
	parts := make(map[string]part)
	for _, p := range l.queue {
		own := parts[p.owner]
		parts[p.owner] = part{own.pushes + 1, own.bytes + p.holds}
	}
	return max(0, slices.IndexFunc(l.queue, func(p *push) bool {
		own := parts[p.owner]
		return own.pushes > l.limits.waiting/4 || own.bytes > l.limits.waitingBytes/4
	}))
}

// takeReady moves as many pushes as there is room for from the queue to the
// running ones, in order. The caller holds mu and starts them.
func (l *fanoutLane) takeReady() (ready []*push) {
	for len(l.queue) > 0 && l.stats.Active < l.limits.running &&
		(l.stats.Active == 0 || l.stats.ActiveBytes+l.queue[0].needs <= l.limits.runningBytes) {
		p := l.take(0)
		l.stats.Active++
		l.stats.ActiveBytes += p.needs
		l.stats.PeakActive = max(l.stats.PeakActive, l.stats.Active)
		l.stats.PeakActiveBytes = max(l.stats.PeakActiveBytes, l.stats.ActiveBytes)
		ready = append(ready, p)
	}
	return ready
}

// start runs every ready push as a task of its own. The one that finishes starts
// the next ones before its own task ends, so a shutdown that waits for the
// running pushes also gives the waiting ones their turn, as long as it lasts.
func (l *fanoutLane) start(ready []*push) {
	for len(ready) > 0 {
		p := ready[0]
		ready = ready[1:]
		perfstats.Observe(perfstats.FanoutAdmission, time.Since(p.queued))
		accepted := harukiBackground.GoFollowUp(p.runner, "upload-"+l.name, func() {
			defer func() {
				count := &l.stats.Completed
				if p.gaveUp {
					count = &l.stats.Dropped
				}
				l.start(l.finish(p, count))
			}()
			p.run(func(bytes int64) { l.start(l.resize(p, bytes)) })
		})
		if !accepted {
			ready = append(ready, l.finish(p, &l.stats.Dropped)...)
			l.drop(p, dropShutdown)
		}
	}
}

func (l *fanoutLane) finish(p *push, count *uint64) (ready []*push) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stats.Active--
	l.stats.ActiveBytes -= p.needs
	*count++
	return l.takeReady()
}

func (l *fanoutLane) resize(p *push, bytes int64) (ready []*push) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stats.ActiveBytes += bytes - p.needs
	p.needs = bytes
	l.stats.PeakActiveBytes = max(l.stats.PeakActiveBytes, l.stats.ActiveBytes)
	return l.takeReady()
}

func (l *fanoutLane) drop(p *push, reason string) {
	if p.discard != nil {
		p.discard()
	}
	const format = "Dropped the %s push of a stored upload before it started: %s (%s waited=%s bytes=%d)"
	waited := time.Since(p.queued).Round(time.Millisecond)
	if p.logger != nil {
		p.logger.Warnf(format, l.name, reason, p.about, waited, p.holds)
		return
	}
	harukiLogger.Warnf(format, l.name, reason, p.about, waited, p.holds)
}

func (l *fanoutLane) close() int {
	l.mu.Lock()
	l.closed = true
	waiting := l.queue
	l.queue = nil
	l.stats.WaitingBytes = 0
	l.stats.Dropped += uint64(len(waiting))
	l.mu.Unlock()
	for _, p := range waiting {
		l.drop(p, dropShutdown)
	}
	return len(waiting)
}

func (l *fanoutLane) snapshot() LaneStats {
	l.mu.Lock()
	defer l.mu.Unlock()
	st := l.stats
	st.Waiting = len(l.queue)
	st.MaxActive, st.MaxWaiting = l.limits.running, l.limits.waiting
	if len(l.queue) > 0 {
		st.OldestWaitMS = time.Since(l.queue[0].queued).Milliseconds()
	}
	return st
}
