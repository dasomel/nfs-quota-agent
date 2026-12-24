package agent

import (
	"context"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// usageDeadlineIntervals is how many sync intervals one collection may take
// before its result is thrown away.
const usageDeadlineIntervals = 5

// usageSampler collects usage in the background so that no scrape has to.
//
// D1 (#302): one collection at a time, on the sync interval. A tick that finds
// one running is skipped. A collection that took longer than the deadline is
// discarded when it returns, and the previous sample stays. Neither the quota
// report nor a walk can be cancelled, so a hung one stops the sampling: Cost: no
// new sample until a restart. Escape hatch: NFSQuotaUsageSampleStale reports it.
type usageSampler struct {
	collect  func() *status.UsageSample
	publish  func(*status.UsageSample)
	now      func() time.Time
	deadline time.Duration
	// started is when the running collection began, nil while there is none.
	started atomic.Pointer[time.Time]
}

// tick starts one collection and returns a channel closed when it is over, or
// nil if the previous one is still running.
func (s *usageSampler) tick(ctx context.Context) <-chan struct{} {
	start := s.now()
	if !s.started.CompareAndSwap(nil, &start) {
		if running := s.started.Load(); running != nil && start.Sub(*running) > s.deadline {
			slog.Warn("Usage collection is past its deadline; keeping the previous sample",
				"started", *running, "deadline", s.deadline)
		}
		return nil
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer s.started.Store(nil)
		sample := s.collect()
		sample.At = s.now()
		if took := sample.At.Sub(start); took > s.deadline {
			slog.Warn("Discarding a usage sample that took longer than its deadline", "took", took, "deadline", s.deadline)
			return
		}
		if ctx.Err() == nil {
			s.publish(sample)
		}
	}()
	return done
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
		publish:  a.publishUsageSample,
		now:      time.Now,
		deadline: usageDeadlineIntervals * a.syncInterval,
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
	a.usageSample.Store(sample)
	a.emitUsageEvents(sample)
}

// UsageSample returns the last completed sample, nil before the first.
func (a *QuotaAgent) UsageSample() *status.UsageSample { return a.usageSample.Load() }
