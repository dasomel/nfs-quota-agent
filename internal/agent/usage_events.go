package agent

import (
	"cmp"
	"math"
	"slices"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/status"
	"github.com/dasomel/nfs-quota-agent/internal/util"
)

const (
	// usageRearmPct is where an announced volume is forgotten: 5 points under
	// NearLimitPct, so that one moving around a threshold as files come and go
	// does not emit at every crossing.
	usageRearmPct = status.NearLimitPct - 5
	// usageEventRepeat is how often a volume still over a threshold is
	// announced again, for an operator who missed it.
	usageEventRepeat = 24 * time.Hour
	// maxUsageEventsPerSample caps one sample's events, so that many volumes
	// over a limit at start-up do not fill the recorder's queue (client-go drops
	// beyond 1000); the rest follow with the next samples.
	maxUsageEventsPerSample = 50
)

const (
	usageBelow = iota
	usageNear
	usageExceeded
)

// usageEventState is what has been announced for a PV.
type usageEventState struct {
	uid types.UID
	// at is the last event of either kind, exceededAt the last QuotaExceeded.
	at, exceededAt time.Time
	// limitMissed is set by one read report that showed no limit.
	limitMissed bool
}

type usageEvent struct {
	pv    *v1.PersistentVolume
	level int
	limit uint64
}

func usageLevel(pct float64) int {
	switch {
	case pct >= status.ExceededPct:
		return usageExceeded
	case pct > status.NearLimitPct:
		return usageNear
	}
	return usageBelow
}

// emitUsageEvents announces the volumes of sample that are near or at their
// limit. Only the sampler calls it, one sample at a time.
//
// D2 (#302): QuotaExceeded is emitted at the limit unless one was within
// usageEventRepeat; QuotaNearLimit, unless any event was. A volume is forgotten
// below usageRearmPct, and when two read reports in a row show no limit for it:
// an emptied mapping file or a report cut short without an error line looks the
// same as a removed limit (#324). A failed report neither counts nor starts the
// count again. The state is in memory. Cost: a limit removed and set again
// within two samples is not announced again (a longer gap still is); after a
// restart or a failover every volume still over a threshold is announced once
// more, and an event the recorder or the API server drops is only repeated a
// period later. Escape hatch: the usage metrics and their alerts do not depend
// on any of this.
func (a *QuotaAgent) emitUsageEvents(sample *status.UsageSample) {
	if !a.HAActive() {
		a.usageEventStates = nil
		return
	}
	snap := a.volumeSnapshot.Load()
	if snap == nil {
		return
	}
	if a.usageEventStates == nil {
		a.usageEventStates = make(map[string]usageEventState)
	}

	var due []usageEvent
	for _, du := range sample.Dirs {
		pv := snap.objects[du.Path]
		if pv == nil {
			continue
		}
		state, known := a.usageEventStates[pv.Name]
		if known && state.uid != pv.UID {
			delete(a.usageEventStates, pv.Name)
			state, known = usageEventState{}, false
		}
		if du.Quota == 0 {
			// A failed report shows no limit either: that is no verdict.
			if known && !sample.ReportFailed {
				if state.limitMissed {
					delete(a.usageEventStates, pv.Name)
				} else {
					state.limitMissed = true
					a.usageEventStates[pv.Name] = state
				}
			}
			continue
		}
		if known && state.limitMissed {
			state.limitMissed = false
			a.usageEventStates[pv.Name] = state
		}
		if du.QuotaPct < usageRearmPct {
			if known {
				delete(a.usageEventStates, pv.Name)
			}
			continue
		}
		level := usageLevel(du.QuotaPct)
		last := state.at
		if level == usageExceeded {
			last = state.exceededAt
		}
		if level == usageBelow || sample.At.Sub(last) < usageEventRepeat {
			continue
		}
		due = append(due, usageEvent{pv: pv, level: level, limit: du.Quota})
	}

	// A PV that no longer names a directory is forgotten.
	named := make(map[string]bool, len(snap.objects))
	for _, pv := range snap.objects {
		named[pv.Name] = true
	}
	for name := range a.usageEventStates {
		if !named[name] {
			delete(a.usageEventStates, name)
		}
	}

	slices.SortFunc(due, func(x, y usageEvent) int {
		return cmp.Or(cmp.Compare(y.level, x.level), cmp.Compare(x.pv.Name, y.pv.Name))
	})
	for _, e := range due[:min(len(due), maxUsageEventsPerSample)] {
		state := a.usageEventStates[e.pv.Name]
		state.uid, state.at = e.pv.UID, sample.At
		if e.level == usageExceeded {
			state.exceededAt = sample.At
		}
		a.usageEventStates[e.pv.Name] = state
		// No live usage figure: the recorder compares messages to de-duplicate.
		limit := util.FormatBytes(int64(min(e.limit, math.MaxInt64)))
		if e.level == usageExceeded {
			a.eventRecorder.Event(e.pv, events.TypeWarning, events.QuotaExceeded,
				"Usage has reached the quota limit of %s", limit)
		} else {
			a.eventRecorder.Event(e.pv, events.TypeNormal, events.QuotaNearLimit,
				"Usage is above %d%% of the quota limit of %s", status.NearLimitPct, limit)
		}
	}
}
