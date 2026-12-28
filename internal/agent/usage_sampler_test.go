package agent

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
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
// directory walk, published with the time it started.
func TestUsageSampler_TickCollectsOnce(t *testing.T) {
	f := newEnforceFixture(t, "xfs")
	f.mkdir(t, "pvc-1")
	if f.a.UsageSample() != nil {
		t.Fatal("a sample before the first tick")
	}
	inner := f.runner.fn
	clock := &testClock{}
	start := clock.now()
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		clock.advance(time.Second)
		if name == "df" {
			return []byte("Filesystem Type\n/dev/sdb1 xfs\n"), nil
		}
		return inner(name, args...)
	}
	s := f.a.newUsageSampler()
	s.now = clock.now
	before := countReportCalls(f.runner.calls)
	wait(t, s.tick(context.Background()))
	if n := countReportCalls(f.runner.calls) - before; n != 1 {
		t.Errorf("%d quota reports for one tick", n)
	}
	got := f.a.UsageSample()
	if got == nil || !got.At.Equal(start) || got.Disk == nil {
		t.Fatalf("sample = %+v", got)
	}
	if len(got.Dirs) != 1 || got.Dirs[0].Path != filepath.Join(f.a.nfsBasePath, "pvc-1") {
		t.Errorf("dirs = %+v", got.Dirs)
	}
}

// A sample says when its quota report could not be read, which leaves every
// directory without a limit.
func TestUsageSampler_ReportFailureIsMarked(t *testing.T) {
	for _, tc := range []struct {
		name, fsType string
		reportErr    error
		want         bool
	}{
		{"read", "xfs", nil, false},
		{"report fails", "xfs", errors.New("boom"), true},
		{"filesystem unknown", "tmpfs", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEnforceFixture(t, "xfs")
			inner := f.runner.fn
			f.runner.fn = func(name string, args ...string) ([]byte, error) {
				switch {
				case name == "df":
					return []byte("Filesystem Type\n/dev/sdb1 " + tc.fsType + "\n"), nil
				case tc.reportErr != nil:
					return nil, tc.reportErr
				}
				return inner(name, args...)
			}
			wait(t, f.a.newUsageSampler().tick(context.Background()))
			if got := f.a.UsageSample(); got == nil || got.ReportFailed != tc.want {
				t.Errorf("sample = %+v, want ReportFailed %v", got, tc.want)
			}
		})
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

// captureLog collects what the default logger writes during the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf, old := new(bytes.Buffer), slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

// A completed collection is published however long it took, stamped with when
// it started: its values are no newer than that.
func TestUsageSampler_LateCollectionIsPublished(t *testing.T) {
	a := NewQuotaAgent(fake.NewSimpleClientset(), t.TempDir(), "/exports", "p")
	a.SetSyncInterval(30 * time.Second)
	clock := &testClock{}
	s, _, release := heldSampler(a, clock)
	for i := range 6 {
		start := clock.now()
		done := s.tick(context.Background())
		if done == nil {
			t.Fatal("tick skipped")
		}
		clock.advance(151 * time.Second)
		release <- struct{}{}
		wait(t, done)
		got := a.UsageSample()
		if got == nil || got.Disk.Used != uint64(i+1) {
			t.Fatalf("round %d: sample = %+v", i, got)
		}
		if !got.At.Equal(start) {
			t.Errorf("round %d: At = %v, want the start %v", i, got.At, start)
		}
	}
}

// A slow collection is warned about once an hour, not every round, and so are
// the ticks skipped behind it.
func TestUsageSampler_SlowWarningsAreRateLimited(t *testing.T) {
	log := captureLog(t)
	a := NewQuotaAgent(fake.NewSimpleClientset(), t.TempDir(), "/exports", "p")
	a.SetSyncInterval(10 * time.Second)
	clock := &testClock{}
	s, _, release := heldSampler(a, clock)
	const late, skipped = "Usage collection was slow", "Usage collection is still running"
	// run is one collection of length took, with two ticks arriving at its end.
	run := func(took time.Duration, wantLate, wantSkipped int) {
		t.Helper()
		log.Reset()
		done := s.tick(context.Background())
		clock.advance(took)
		s.tick(context.Background())
		s.tick(context.Background())
		release <- struct{}{}
		wait(t, done)
		if l, k := strings.Count(log.String(), late), strings.Count(log.String(), skipped); l != wantLate || k != wantSkipped {
			t.Errorf("took %v: %d late and %d skipped warnings, want %d and %d: %s", took, l, k, wantLate, wantSkipped, log)
		}
	}
	// Slow is more than five intervals.
	run(50*time.Second, 0, 0)
	run(50*time.Second+time.Nanosecond, 1, 1)
	if !strings.Contains(log.String(), "took=50.000000001s") {
		t.Errorf("how long it took is not said: %s", log)
	}
	run(time.Minute, 0, 0)
	clock.advance(time.Hour)
	run(time.Minute, 1, 1)
}

// A panic is one failed sample: the previous one stays and the next tick
// collects again.
func TestUsageSampler_PanicKeepsPreviousSample(t *testing.T) {
	log := captureLog(t)
	a := NewQuotaAgent(fake.NewSimpleClientset(), t.TempDir(), "/exports", "p")
	s := a.newUsageSampler()
	n := 0
	s.collect = func() *status.UsageSample {
		n++
		if n == 2 {
			panic("broken report")
		}
		return &status.UsageSample{Disk: &status.DiskUsage{Used: uint64(n)}}
	}
	run := func() *status.UsageSample {
		t.Helper()
		done := s.tick(context.Background())
		if done == nil {
			t.Fatal("tick skipped")
		}
		wait(t, done)
		return a.UsageSample()
	}
	first := run()
	if got := run(); got != first {
		t.Errorf("sample = %+v, want the previous one", got)
	}
	if !strings.Contains(log.String(), "level=ERROR") || !strings.Contains(log.String(), `panic="broken report"`) {
		t.Errorf("log = %s", log)
	}
	if got := run(); got == nil || got.Disk.Used != 3 {
		t.Errorf("sample after the panic = %+v", got)
	}
}

// A collection that panics every round logs its stack once an hour, and at once
// when it panics with something else.
func TestUsageSampler_PanicLogsAreRateLimited(t *testing.T) {
	log := captureLog(t)
	a := NewQuotaAgent(fake.NewSimpleClientset(), t.TempDir(), "/exports", "p")
	s := a.newUsageSampler()
	clock := &testClock{}
	s.now = clock.now
	value := ""
	s.collect = func() *status.UsageSample { panic(value) }
	run := func(after time.Duration, panics, want string) {
		t.Helper()
		log.Reset()
		clock.advance(after)
		value = panics
		wait(t, s.tick(context.Background()))
		got := log.String()
		if want == "" {
			if got != "" {
				t.Errorf("%v after, panic %q: logged %s", after, panics, got)
			}
		} else if strings.Count(got, "Usage collection panicked") != 1 || !strings.Contains(got, "panic="+panics+" ") ||
			!strings.Contains(got, want) || !strings.Contains(got, "stack=") {
			t.Errorf("%v after, panic %q: want %s, log %s", after, panics, want, got)
		}
	}
	run(0, "one", "notLogged=0 ")
	run(time.Minute, "one", "")
	run(time.Hour-time.Minute-time.Nanosecond, "one", "")
	run(time.Nanosecond, "one", "notLogged=2 ")
	run(time.Minute, "one", "")
	run(time.Minute, "two", "notLogged=1 ")
	run(time.Minute, "two", "")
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
