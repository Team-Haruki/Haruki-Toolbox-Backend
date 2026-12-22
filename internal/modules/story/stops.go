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
	worked bool      // the service has answered a later request
}

// runStops keeps them by scenario ID, in memory only. Nearly all of these
// episodes just met an outage and are tried again as soon as it is over. But
// some gateways answer a single unwanted text with a 403 or a 5xx, and that
// must not end every run at the same place. Such a text shows when it ends
// another run although the service worked in between.
type runStops map[string]runStop

// add notes that a run ended at the episode.
func (r runStops) add(id string, at time.Time) {
	stop := r[id]
	if stop.count == 0 || stop.worked {
		stop.count++
	}
	stop.at, stop.worked = at, false
	r[id] = stop
}

// serviceWorked notes that the service answered a request sent at that time.
func (r runStops) serviceWorked(sent time.Time) {
	for id, stop := range r {
		if sent.After(stop.at) {
			stop.worked = true
			r[id] = stop
		}
	}
}

// unproven reports whether an episode is held back only because the service
// has not answered anything since.
func (r runStops) unproven() bool {
	for _, stop := range r {
		if stop.count == 1 && !stop.worked {
			return true
		}
	}
	return false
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

// split takes the suspects out of the pending episodes. They come in the order
// in which they ended a run, so that each one gets its turn.
func (r runStops) split(pending []*Episode) (others, suspects []*Episode) {
	for _, ep := range pending {
		if r.suspect(ep.ScenarioID) {
			suspects = append(suspects, ep)
		} else {
			others = append(others, ep)
		}
	}
	slices.SortStableFunc(suspects, func(a, b *Episode) int { return r[a.ScenarioID].at.Compare(r[b.ScenarioID].at) })
	return others, suspects
}
