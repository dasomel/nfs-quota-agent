package agent

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/status"
)

type testClock struct{ ns atomic.Int64 }

func (c *testClock) now() time.Time          { return time.Unix(1700000000, c.ns.Load()) }
func (c *testClock) advance(d time.Duration) { c.ns.Add(int64(d)) }

// heldSampler is a sampler whose collections wait for release.
func heldSampler(a *QuotaAgent, clock *testClock) (s *usageSampler, collections *atomic.Int64, release chan struct{}) {
	collections, release = new(atomic.Int64), make(chan struct{})
	s = a.newUsageSampler()
	s.now = clock.now
	s.collect = func() *status.UsageSample {
		n := collections.Add(1)
		<-release
		return &status.UsageSample{Disk: &status.DiskUsage{Used: uint64(n)}}
	}
	return s, collections, release
}

func wait(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out")
	}
}

// One tick is one collection by the real collector: the quota report and the
// directory walk, published with the time it ended.
func TestUsageSampler_TickCollectsOnce(t *testing.T) {
	f := newEnforceFixture(t, "xfs")
	f.mkdir(t, "pvc-1")
	if f.a.UsageSample() != nil {
		t.Fatal("a sample before the first tick")
	}
	inner := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if name == "df" {
			return []byte("Filesystem Type\n/dev/sdb1 xfs\n"), nil
		}
		return inner(name, args...)
	}
	clock := &testClock{}
	s := f.a.newUsageSampler()
	s.now = clock.now
	before := countReportCalls(f.runner.calls)
	wait(t, s.tick(context.Background()))
	if n := countReportCalls(f.runner.calls) - before; n != 1 {
		t.Errorf("%d quota reports for one tick", n)
	}
	got := f.a.UsageSample()
	if got == nil || !got.At.Equal(clock.now()) || got.Disk == nil {
		t.Fatalf("sample = %+v", got)
	}
	if len(got.Dirs) != 1 || got.Dirs[0].Path != filepath.Join(f.a.nfsBasePath, "pvc-1") {
		t.Errorf("dirs = %+v", got.Dirs)
	}
}

// While a collection runs, readers get the previous sample at once and further
// ticks are skipped.
func TestUsageSampler_SlowCollectionSkipsTicks(t *testing.T) {
	a := NewQuotaAgent(fake.NewSimpleClientset(), t.TempDir(), "/exports", "p")
	s, collections, release := heldSampler(a, &testClock{})
	done := s.tick(context.Background())
	if a.UsageSample() != nil {
		t.Error("a sample while the first collection runs")
	}
	if s.tick(context.Background()) != nil {
		t.Error("a second collection started beside the first")
	}
	release <- struct{}{}
	wait(t, done)
	if n := collections.Load(); n != 1 {
		t.Errorf("collections = %d", n)
	}
	next := s.tick(context.Background())
	if next == nil {
		t.Fatal("no collection after the slow one ended")
	}
	release <- struct{}{}
	wait(t, next)
}

func TestUsageSampler_PastDeadlineKeepsPreviousSample(t *testing.T) {
	a := NewQuotaAgent(fake.NewSimpleClientset(), t.TempDir(), "/exports", "p")
	a.SetSyncInterval(10 * time.Second)
	clock := &testClock{}
	s, _, release := heldSampler(a, clock)
	run := func(took time.Duration) *status.UsageSample {
		t.Helper()
		done := s.tick(context.Background())
		if done == nil {
			t.Fatal("tick skipped")
		}
		clock.advance(took)
		release <- struct{}{}
		wait(t, done)
		return a.UsageSample()
	}
	// The deadline is five intervals.
	first := run(50 * time.Second)
	if first == nil {
		t.Fatal("a collection on its deadline was discarded")
	}
	if got := run(50*time.Second + time.Nanosecond); got != first {
		t.Errorf("sample = %+v, want the previous one", got)
	}
}

func TestUsageSampler_StartSamplesAtOnceAndStops(t *testing.T) {
	a := NewQuotaAgent(fake.NewSimpleClientset(), t.TempDir(), "/exports", "p")
	clock := &testClock{}
	s, collections, release := heldSampler(a, clock)
	ctx, cancel := context.WithCancel(context.Background())
	ticks, stopped := make(chan time.Time), make(chan struct{})
	go func() { defer close(stopped); s.run(ctx, ticks) }()
	release <- struct{}{} // the collection run starts without a tick
	cancel()
	wait(t, stopped)
	if n := collections.Load(); n != 1 {
		t.Errorf("collections = %d", n)
	}

	// The agent's own start and stop.
	withFakeRunner(t, &fakeRunner{fn: func(string, ...string) ([]byte, error) { return nil, nil }})
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	wait(t, a.StartUsageSampler(ctx))
}

// A collection that ends after shutdown publishes nothing: the event recorder
// is being shut down.
func TestUsageSampler_NothingPublishedAfterShutdown(t *testing.T) {
	a := NewQuotaAgent(fake.NewSimpleClientset(), t.TempDir(), "/exports", "p")
	s, _, release := heldSampler(a, &testClock{})
	ctx, cancel := context.WithCancel(context.Background())
	done := s.tick(ctx)
	cancel()
	release <- struct{}{}
	wait(t, done)
	if a.UsageSample() != nil {
		t.Error("published after shutdown")
	}
}
