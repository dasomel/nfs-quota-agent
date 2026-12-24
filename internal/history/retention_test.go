/*
Copyright 2024 The Kubernetes Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package history

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/status"
)

const (
	day  = 24 * time.Hour
	tick = 5 * time.Minute
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newClockStore(t testing.TB, retention time.Duration) (*Store, *clock) {
	t.Helper()
	s, err := NewStore(filepath.Join(t.TempDir(), "history.json"), tick, retention)
	if err != nil {
		t.Fatal(err)
	}
	c := &clock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	s.now = c.now
	return s, c
}

func usagesOf(n int, used uint64) []status.DirUsage {
	usages := make([]status.DirUsage, n)
	for i := range usages {
		usages[i] = status.DirUsage{Path: fmt.Sprintf("/export/ns/pvc-%04d", i), Used: used, Quota: 10 << 30}
	}
	return usages
}

// run records n directories every interval for span; used is the tick number,
// so a change equals the ticks between the baseline and now.
func run(s *Store, c *clock, n int, span time.Duration) (ticks uint64) {
	for elapsed := time.Duration(0); elapsed <= span; elapsed += tick {
		s.add(usagesOf(n, ticks))
		c.t = c.t.Add(tick)
		ticks++
	}
	c.t = c.t.Add(-tick)
	return ticks - 1
}

// assertMonth checks that the 24h, 7d and 30d changes are measured from a
// sample within that window's resolution.
func assertMonth(t *testing.T, s *Store, path string) {
	t.Helper()
	trend := s.GetTrend(path)
	if trend == nil {
		t.Fatal("no trend")
	}
	for name, want := range map[string]struct {
		change           int64
		window, coarsest time.Duration
	}{
		"24h": {trend.Change24h, day, tick},
		"7d":  {trend.Change7d, 7 * day, time.Hour},
		"30d": {trend.Change30d, 30 * day, 6 * time.Hour},
	} {
		w := trend.ChangeWindows[name]
		span := time.Duration(w.SpanSeconds) * time.Second
		if !w.Complete || span < want.window || span > want.window+want.coarsest {
			t.Errorf("%s: window = %+v (span %v)", name, w, span)
		}
		if want.change != int64(span/tick) {
			t.Errorf("%s: change = %d, want %d", name, want.change, span/tick)
		}
	}
}

func TestRetention_MonthOfSamples(t *testing.T) {
	for _, n := range []int{1, 11, 12} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			s, c := newClockStore(t, 30*day)
			run(s, c, n, 45*day)
			assertMonth(t, s, "/export/ns/pvc-0000")
			if got := c.t.Sub(time.UnixMilli(s.series["/export/ns/pvc-0000"][0].ms)); got > 30*day+6*time.Hour {
				t.Errorf("kept a sample %v old", got)
			}
		})
	}
}

// base makes used counts as long in the file as real byte counts are.
const base = uint64(1) << 40

// seed fills the store with a month of already thinned samples, which is far
// cheaper than running 4.3M samples through add.
func seed(s *Store, c *clock, n int) {
	var points []point
	ticks := int64((30*day + 6*time.Hour) / tick)
	for i := int64(0); i <= ticks; i++ {
		points = append(points, point{ms: c.t.Add(time.Duration(i-ticks) * tick).UnixMilli(), used: base + uint64(i), quota: 10 << 30})
	}
	points = thinSeries(points, c.t, s.retention, s.interval, 1)
	for _, u := range usagesOf(n, 0) {
		s.series[u.Path] = append([]point(nil), points...)
	}
}

func TestRetention_500Directories(t *testing.T) {
	s, c := newClockStore(t, 30*day)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	seed(s, c, 500)
	ticks := uint64((30*day + 6*time.Hour) / tick)

	start := time.Now()
	c.t = c.t.Add(tick)
	s.add(usagesOf(500, base+ticks+1))
	compaction := time.Since(start)

	runtime.GC()
	runtime.ReadMemStats(&after)
	start = time.Now()
	if err := s.Record(nil); err != nil {
		t.Fatal(err)
	}
	save := time.Since(start)
	info, err := os.Stat(s.filePath)
	if err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	response, err := json.Marshal(s.GetAllTrends())
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("samples=%d add+compact=%v compact+save=%v file=%d heap=%d trends=%v/%d bytes",
		s.total, compaction, save, info.Size(), after.HeapAlloc-before.HeapAlloc, time.Since(start), len(response))

	if s.total > maxPoints {
		t.Errorf("samples = %d, over %d", s.total, maxPoints)
	}
	// Measured per sample here, scaled to the bound on samples.
	if perSample := info.Size() / int64(s.total); perSample*maxPoints > maxFileBytes/2 {
		t.Errorf("file = %d bytes, %d a sample", info.Size(), perSample)
	}
	if heap := after.HeapAlloc - before.HeapAlloc; heap > 32<<20 {
		t.Errorf("heap = %d bytes", heap)
	}
	sent := 0
	for _, trend := range s.GetAllTrends() {
		sent += len(trend.History)
		if !trend.ChangeWindows["30d"].Complete {
			t.Fatalf("%s: no 30-day baseline", trend.Path)
		}
	}
	if sent > maxTrendPoints {
		t.Errorf("trends carry %d samples", sent)
	}
	assertMonth(t, s, "/export/ns/pvc-0499")

	reloaded, err := NewStore(s.filePath, tick, 30*day)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.total != s.total || len(reloaded.series) != 500 {
		t.Errorf("reloaded %d samples in %d series, want %d in 500", reloaded.total, len(reloaded.series), s.total)
	}
}

// Past the bound the store coarsens before it forgets the month.
func TestRetention_BoundKeepsTheSpan(t *testing.T) {
	for _, bound := range []int{3000, 200} {
		s, c := newClockStore(t, 30*day)
		s.maxPoints = bound
		run(s, c, 10, 40*day)
		if s.total > bound {
			t.Errorf("bound %d: %d samples", bound, s.total)
		}
		trend := s.GetTrend("/export/ns/pvc-0000")
		if trend == nil || trend.Current != uint64(40*day/tick) {
			t.Fatalf("bound %d: newest sample lost: %+v", bound, trend)
		}
		if bound == 3000 && !trend.ChangeWindows["30d"].Complete {
			t.Errorf("bound %d: the month was dropped instead of coarsened", bound)
		}
		if bound == 200 && trend.ChangeWindows["30d"].Complete {
			t.Errorf("bound %d: claims a month it cannot hold", bound)
		}
	}
}

func TestShortHistoryIsReported(t *testing.T) {
	s, c := newClockStore(t, 30*day)
	run(s, c, 1, 2*day)
	trend := s.GetTrend("/export/ns/pvc-0000")
	for name, complete := range map[string]bool{"24h": true, "7d": false, "30d": false} {
		if got := trend.ChangeWindows[name]; got.Complete != complete {
			t.Errorf("%s = %+v", name, got)
		}
	}
	// Two days of samples, to the hour that older ones are thinned to.
	span := time.Duration(trend.ChangeWindows["30d"].SpanSeconds) * time.Second
	if span > 2*day || span < 2*day-time.Hour {
		t.Errorf("30d span = %v, want 2 days", span)
	}
	if got := s.Coverage("/export/ns/pvc-0000", c.t.Add(-7*day)); got.Complete || got.AvailableFrom == "" {
		t.Errorf("coverage = %+v", got)
	}
	if got := s.Coverage("/export/ns/pvc-0000", c.t.Add(-day)); !got.Complete {
		t.Errorf("coverage = %+v", got)
	}
}

// testdata/history-v0.7.0.json is the layout v0.7.0 wrote.
func TestLoadsVersion070File(t *testing.T) {
	old, err := os.ReadFile("testdata/history-v0.7.0.json")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "history.json")
	if err := os.WriteFile(filepath.Clean(path), old, 0o600); err != nil { //nolint:gosec // a path under t.TempDir
		t.Fatal(err)
	}
	s, err := NewStore(path, tick, 30*day)
	if err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC) }
	if err := s.Record([]status.DirUsage{{Path: "/export/a", Used: 400, Quota: 1000}}); err != nil {
		t.Fatal(err)
	}

	s2, err := NewStore(path, tick, 30*day)
	if err != nil {
		t.Fatal(err)
	}
	got := s2.Query("/export/a", time.Time{}, time.Time{})
	if len(got) != 3 || got[0].Used != 100 || got[1].Used != 200 || got[2].Used != 400 || got[0].UsedPct != 10 || got[0].DirName != "a" {
		t.Errorf("/export/a = %+v", got)
	}
	if got := s2.Query("/export/b", time.Time{}, time.Time{}); len(got) != 1 || got[0].Used != 7 || got[0].Quota != 0 {
		t.Errorf("/export/b = %+v", got)
	}
}

func TestUnreadableFileIsSetAside(t *testing.T) {
	for name, content := range map[string]string{
		"empty":       "",
		"truncated":   `{"version":2,"series":[{"path":"/a","points":[[17`,
		"garbage":     "\x00\x00\x00",
		"wrong types": `{"version":2,"series":[{"path":"/a","points":[["x",1,2]]}]}`,
		"newer":       `{"version":99}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "history.json")
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := NewStore(path, tick, 30*day)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Record(usagesOf(1, 1)); err != nil {
				t.Fatal(err)
			}
			copies, err := filepath.Glob(path + ".unreadable.*")
			if err != nil || len(copies) != 1 {
				t.Fatalf("copies = %v, %v", copies, err)
			}
			if kept, err := os.ReadFile(filepath.Clean(copies[0])); err != nil || string(kept) != content {
				t.Errorf("original not kept: %q, %v", kept, err)
			}
		})
	}
}

func TestConcurrentRecordAndRead(t *testing.T) {
	s, err := NewStore(filepath.Join(t.TempDir(), "history.json"), tick, 30*day)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	for range 2 {
		go func() {
			var err error
			for range 20 {
				if e := s.Record(usagesOf(5, 1)); e != nil {
					err = e
				}
				s.GetAllTrends()
				s.GetHistoryStats()
			}
			done <- err
		}()
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
}
