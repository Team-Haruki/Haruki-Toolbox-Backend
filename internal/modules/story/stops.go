package story

import (
	"slices"
	"time"
)

// runStop is what is known about an episode at which a run ended because the
// translation service failed.
type runStop struct {
	count  int       // how often that happened; one outage counts once
	at     time.Time // the latest time
	worked bool      // the service has translated something since
}

// runStops keeps them by scenario ID, in memory only. Nearly all of these
// episodes just met an outage and are tried again as soon as it is over. But
// some gateways answer a single unwanted text with a 403 or a 5xx, and that
// must not end every run at the same place. Such a text shows when it ends
// another run although the service worked in between.
type runStops map[string]runStop

// add notes that a run ended at the episode.
func (r runStops) add(id string) {
	stop := r[id]
	if stop.count != 1 || stop.worked {
		stop.count++
	}
	stop.at, stop.worked = time.Now(), false
	r[id] = stop
}

// serviceWorked notes that a run translated something.
func (r runStops) serviceWorked() {
	for id, stop := range r {
		stop.worked = true
		r[id] = stop
	}
}

// suspect reports whether the episode may end the next run as well: the
// outage it met is not known to be over, or it was not an outage.
func (r runStops) suspect(id string) bool {
	stop, ok := r[id]
	return ok && (stop.count > 1 || !stop.worked)
}

// waiting reports whether a suspect has to stay out of this run. It waits
// like an episode that failed on its own account.
func (r runStops) waiting(id string) bool {
	return r.suspect(id) && time.Since(r[id].at) < retryAfter(r[id].count)
}

// putLast moves the suspects behind all others, the one that ended a run
// longest ago first.
func (r runStops) putLast(pending []*Episode) {
	since := func(ep *Episode) time.Time {
		if r.suspect(ep.ScenarioID) {
			return r[ep.ScenarioID].at
		}
		return time.Time{}
	}
	slices.SortStableFunc(pending, func(a, b *Episode) int { return since(a).Compare(since(b)) })
}
