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
	"bytes"
	"errors"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

// simulate collects n directories for 40 days and returns how many collections
// after day 30 had a 30-day baseline for every directory, and how many there
// were. Four directories with a proportionally smaller bound stand for n: all
// directories are collected at once, so only the samples per directory matter.
func simulate(t *testing.T, n int) (complete, total int, s *Store) {
	t.Helper()
	const sim = 4
	s, c := newClockStore(t, 30*day)
	s.maxPoints = maxPoints * sim / n
	r := rand.New(rand.NewPCG(303, uint64(n))) //nolint:gosec // seeded so that the jitter repeats
	start := c.t
	for tickNo := 0; tickNo <= int(40*day/tick); tickNo++ {
		c.t = start.Add(time.Duration(tickNo)*tick + time.Duration(r.IntN(101)-50)*time.Millisecond)
		s.add(usagesOf(sim, uint64(tickNo)))
		if s.total > s.maxPoints {
			t.Fatalf("n=%d: %d samples over the bound %d", n, s.total, s.maxPoints)
		}
		// Day 30 plus one interval, so that the first sample is surely 30 days old.
		if c.t.Sub(start) < 30*day+tick {
			continue
		}
		total++
		ok := len(s.series) == sim
		for _, points := range s.series {
			ok = ok && points[0].ms <= c.t.Add(-30*day).UnixMilli()
			if newest := points[len(points)-1]; newest.used != uint64(tickNo) {
				t.Fatalf("n=%d: newest sample lost at tick %d", n, tickNo)
			}
		}
		if ok {
			complete++
		}
	}
	return complete, total, s
}

func TestRetention_MonthSurvivesTheBound(t *testing.T) {
	for _, n := range []int{12, 100, 500, 700, 1000, 2000, 5000} {
		complete, total, s := simulate(t, n)
		t.Logf("n=%d: complete %d/%d, %d samples a directory", n, complete, total, s.total/len(s.series))
		if complete != total {
			t.Errorf("n=%d: 30-day window complete at %d of %d collections", n, complete, total)
		}
	}
}

// Above the documented scale the bound and the newest sample still hold, and
// the change says when it covers less than a month.
func TestRetention_AboveTheGuarantee(t *testing.T) {
	complete, total, s := simulate(t, 8000)
	t.Logf("n=8000: complete %d/%d", complete, total)
	w := s.GetTrend("/export/ns/pvc-0000").ChangeWindows["30d"]
	if complete == total || w.Complete {
		t.Errorf("complete %d/%d, window %+v: expected to degrade", complete, total, w)
	}
}

func TestBoundWithFutureSamplesTerminates(t *testing.T) {
	s, c := newClockStore(t, 30*day)
	s.maxPoints = 200
	run(s, c, 3, 5*time.Hour)
	s.maxPoints = 5
	c.t = c.t.Add(-10 * day)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.add(usagesOf(3, 1))
		s.add(usagesOf(40, 1)) // more directories than samples allowed
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("add does not return")
	}
	if s.total > 5 {
		t.Errorf("%d samples", s.total)
	}
}

// Usage is a level, not a flow: the sample that stands for a period is the one
// it ended with.
func TestThinningKeepsTheLastSampleOfAPeriod(t *testing.T) {
	s, c := newClockStore(t, 30*day)
	run(s, c, 1, 3*day)
	checked := 0
	// The first sample of all is kept as the stand-in baseline.
	for _, p := range s.series["/export/ns/pvc-0000"][1:] {
		if c.t.Sub(time.UnixMilli(p.ms)) <= 27*time.Hour {
			continue
		}
		// The first period starts with the first sample, on the hour.
		if got := time.UnixMilli(p.ms).UTC().Minute(); got != 55 {
			t.Errorf("kept minute %d of an hour, want 55", got)
		}
		checked++
	}
	if checked < 40 {
		t.Fatalf("checked only %d thinned samples", checked)
	}
}

// A file that could not be read for a reason other than its content is intact
// and must not be replaced.
func TestLoadErrorDoesNotOverwrite(t *testing.T) {
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	// A link to itself cannot be opened, also not by root.
	path := filepath.Join(t.TempDir(), "history.json")
	if err := os.Symlink(path, path); err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(path, tick, 30*day)
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := s.Record(usagesOf(1, 1)); err != nil {
			t.Fatal(err)
		}
	}
	if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("existing file replaced: %v %v", info, err)
	}
	if s.total != 0 {
		t.Errorf("%d samples held while the file is unread", s.total)
	}
	if got := bytes.Count(logs.Bytes(), []byte("level=WARN")); got != 1 {
		t.Errorf("warned %d times:\n%s", got, logs.String())
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	old := `{"version":2,"series":[{"path":"/a","points":[[1767225600000,7,9]]}]}`
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return time.UnixMilli(1767225600000).Add(tick) }
	if err := s.Record(usagesOf(1, 1)); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewStore(path, tick, 30*day)
	if err != nil {
		t.Fatal(err)
	}
	if len(reloaded.series["/a"]) != 1 || reloaded.total != 2 {
		t.Errorf("after the retry: %d samples in %v", reloaded.total, reloaded.series)
	}
}

func TestUnreadableCopiesAreKeptAndBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "history.json")
	for i := range 5 {
		if err := os.WriteFile(path, []byte{'x', byte('0' + i)}, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewStore(path, tick, 30*day); err != nil {
			t.Fatal(err)
		}
	}
	copies, err := filepath.Glob(path + ".unreadable.*")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, c := range copies {
		data, err := os.ReadFile(filepath.Clean(c))
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, string(data))
	}
	if len(got) != 3 || got[0] != "x2" || got[1] != "x3" || got[2] != "x4" {
		t.Errorf("kept %q, want the three newest", got)
	}
}

// A power cut must find either the old file or the whole new one: the data is
// synced before the rename and the directory after it.
func TestSaveSyncsBeforeAndAfterTheRename(t *testing.T) {
	s, _ := newClockStore(t, 30*day)
	var ops []string
	s.syncFile = func(f *os.File) error {
		ops = append(ops, "sync "+filepath.Base(f.Name()))
		return f.Sync()
	}
	s.rename = func(from, to string) error {
		ops = append(ops, "rename")
		return os.Rename(from, to)
	}
	if err := s.Record(usagesOf(1, 1)); err != nil {
		t.Fatal(err)
	}
	want := []string{"sync history.json.tmp", "rename", "sync " + filepath.Base(filepath.Dir(s.filePath))}
	if !slices.Equal(ops, want) {
		t.Errorf("ops = %q, want %q", ops, want)
	}

	ops = nil
	s.syncFile = func(*os.File) error { return errors.New("injected") }
	if err := s.Record(usagesOf(1, 2)); err == nil || slices.Contains(ops, "rename") {
		t.Errorf("err = %v, ops = %q: renamed an unsynced file", err, ops)
	}
}
