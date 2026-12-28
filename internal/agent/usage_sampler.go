package agent

import (
	"context"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync/atomic"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/status"
)

const (
	// usageSlowIntervals is how many sync intervals one collection may take
	// before it is logged as slow.
	usageSlowIntervals = 5
	// usageSlowWarnEvery limits each slow-collection warning and the log of a
	// repeating panic, so that a permanently slow or broken export does not log
	// every round.
	usageSlowWarnEvery = time.Hour
)

// usageSampler collects usage in the background so that no scrape has to.
//
// D1 (#302): one collection at a time, on the sync interval. A tick that finds
// one running is skipped. A completed collection is published however long it
// took, stamped with when it started: what it replaces is older. A panic in one
// loses that sample only. Neither the quota report nor a walk can be cancelled,
// so a hung one stops the sampling: Cost: no new sample until a restart. Escape
// hatch: NFSQuotaUsageSampleStale reports it.
type usageSampler struct {
	collect   func() *status.UsageSample
	publish   func(*status.UsageSample)
	now       func() time.Time
	slowAfter time.Duration
	// started is when the running collection began, nil while there is none.
	started atomic.Pointer[time.Time]
	// When each warning was last logged: skippedWarned belongs to tick's
	// caller, slowWarned to the collection, of which there is one at a time.
	skippedWarned, slowWarned time.Time
	// The last panic that was logged and the ones like it since; they belong to
	// the collection too.
	panicLogged     string
	panicWarned     time.Time
	panicsNotLogged int
}

// tick starts one collection and returns a channel closed when it is over, or
// nil if the previous one is still running.
func (s *usageSampler) tick(ctx context.Context) <-chan struct{} {
	start := s.now()
	if !s.started.CompareAndSwap(nil, &start) {
		if running := s.started.Load(); running != nil && start.Sub(*running) > s.slowAfter && start.Sub(s.skippedWarned) >= usageSlowWarnEvery {
			s.skippedWarned = start
			slog.Warn("Usage collection is still running; keeping the previous sample", "started", *running)
		}
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer s.started.Store(nil)
		sample := s.collectRecovered()
		if sample == nil {
			return
		}
		sample.At = start
		end := s.now()
		if took := end.Sub(start); took > s.slowAfter && end.Sub(s.slowWarned) >= usageSlowWarnEvery {
			s.slowWarned = end
			slog.Warn("Usage collection was slow", "took", took, "slowAfter", s.slowAfter)
		}
		if ctx.Err() == nil {
			s.publish(sample)
		}
	}()
	return done
}

// collectRecovered is collect with a panic turned into no sample. It runs on
// the sampler's own goroutine, where one would otherwise end the agent.
func (s *usageSampler) collectRecovered() (sample *status.UsageSample) {
	defer func() {
		if p := recover(); p != nil {
			sample = nil
			value, now := fmt.Sprint(p), s.now()
			if value == s.panicLogged && now.Sub(s.panicWarned) < usageSlowWarnEvery {
				s.panicsNotLogged++
				return
			}
			slog.Error("Usage collection panicked; keeping the previous sample", "panic", p, "notLogged", s.panicsNotLogged, "stack", string(debug.Stack()))
			s.panicLogged, s.panicWarned, s.panicsNotLogged = value, now, 0
		}
	}()
	return s.collect()
}

// run samples at once and then on every tick, until ctx ends.
func (s *usageSampler) run(ctx context.Context, ticks <-chan time.Time) {
	for ctx.Err() == nil {
		s.tick(ctx)
		select {
		case <-ctx.Done():
		case <-ticks:
		}
	}
}

func (a *QuotaAgent) newUsageSampler() *usageSampler {
	return &usageSampler{
		collect: func() *status.UsageSample {
			return status.CollectUsage(a.nfsBasePath, a.projectsFile, a.projidFile)
		},
		publish:   a.publishUsageSample,
		now:       time.Now,
		slowAfter: usageSlowIntervals * a.syncInterval,
	}
}

// StartUsageSampler samples usage every sync interval until ctx ends; the
// returned channel is closed once no further collection will start. Like the
// SetXxx methods it reads, it is called after configuration, and only where the
// metrics endpoint is served.
func (a *QuotaAgent) StartUsageSampler(ctx context.Context) <-chan struct{} {
	s := a.newUsageSampler()
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(a.syncInterval)
		defer ticker.Stop()
		s.run(ctx, ticker.C)
	}()
	return stopped
}

func (a *QuotaAgent) publishUsageSample(sample *status.UsageSample) {
	previous := a.usageSample.Swap(sample)
	// Once per change, not per sample.
	switch was := previous != nil && previous.ReportFailed; {
	case sample.ReportFailed && !was:
		slog.Warn("Quota limits are unknown", "error", sample.ReportError)
	case !sample.ReportFailed && was:
		slog.Info("Quota limits can be read again")
	}
	a.emitUsageEvents(sample)
}

// UsageSample returns the last completed sample, nil before the first.
func (a *QuotaAgent) UsageSample() *status.UsageSample { return a.usageSample.Load() }
