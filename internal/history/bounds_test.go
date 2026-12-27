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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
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

// loadByUnmarshal is what load did before it decoded the file as a stream: the
// whole file through json.Unmarshal. ok is false where the file was set aside.
func loadByUnmarshal(raw []byte) (series map[string][]point, ok bool) {
	var data struct {
		Version int `json:"version"`
		Series  []struct {
			Path   string      `json:"path"`
			Points [][3]uint64 `json:"points"`
		} `json:"series"`
		Data
	}
	if json.Unmarshal(raw, &data) != nil || data.Version > fileVersion {
		return nil, false
	}
	series = map[string][]point{}
	for _, e := range data.Entries {
		series[e.Path] = append(series[e.Path], point{ms: e.Timestamp.UnixMilli(), used: e.Used, quota: e.Quota})
	}
	for _, s := range data.Series {
		for _, p := range s.Points {
			series[s.Path] = append(series[s.Path], point{ms: int64(p[0]), used: p[1], quota: p[2]}) //nolint:gosec // as load
		}
	}
	for _, points := range series {
		slices.SortStableFunc(points, comparePoints)
	}
	return series, true
}

// assertLoadsAsBefore writes raw as the history file and compares the store
// with loadByUnmarshal: the same samples, or none and the file set aside whole.
func assertLoadsAsBefore(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.WriteFile(path, raw, 0o600); err != nil { //nolint:gosec // a path in t.TempDir
		t.Fatal(err)
	}
	s, err := NewStore(path, tick, 30*day)
	if err != nil {
		t.Fatal(err)
	}
	want, ok := loadByUnmarshal(raw)
	total := 0
	for _, points := range want {
		total += len(points)
	}
	if s.unloaded || s.total != total {
		t.Errorf("%.200q: unloaded %v, %d samples, want %d", raw, s.unloaded, s.total, total)
	}
	if len(s.series) != len(want) || (len(want) > 0 && !reflect.DeepEqual(s.series, want)) {
		t.Errorf("%.200q:\n got %v\nwant %v", raw, s.series, want)
	}
	copies, err := filepath.Glob(path + ".unreadable.*")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		if len(copies) != 0 {
			t.Errorf("%.200q: set aside", raw)
		}
		return
	}
	if len(copies) != 1 {
		t.Fatalf("%.200q: %d files set aside, want 1", raw, len(copies))
	}
	kept, err := os.ReadFile(filepath.Clean(copies[0]))
	if err != nil || !bytes.Equal(kept, raw) {
		t.Errorf("%.200q: copy = %q, %v", raw, kept, err)
	}
	if err := os.Remove(copies[0]); err != nil {
		t.Fatal(err)
	}
}

func quietLogs(t *testing.T) {
	t.Helper()
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
}

// Both layouts in one file, with equal timestamps so that the order shows.
const mixedFile = `{"version":2,"series":[{"path":"/a","points":[[5000,1,2],[1000,3,4]]},{"points":[[1000,5,6]],"path":"/b"}],` +
	`"entries":[{"timestamp":"1970-01-01T00:00:01Z","path":"/a","dirName":"a","used":7,"quota":8,"usedPct":87.5},` +
	`{"timestamp":"1970-01-01T09:00:05+09:00","path":"/c","used":9}]}`

func TestLoadEqualsUnmarshal(t *testing.T) {
	quietLogs(t)
	v070, err := os.ReadFile("testdata/history-v0.7.0.json")
	if err != nil {
		t.Fatal(err)
	}
	const series = `"series":[{"path":"/a","points":[[1000,1,2]]}]`
	const entry = `{"timestamp":"1970-01-01T00:00:01Z","path":"/a","used":1}`
	files := []string{
		string(v070), mixedFile,
		// Key order, case, unknown and repeated keys.
		`{` + series + `,"version":2}`,
		`{` + series + `,"version":3}`,
		`{"version":3,` + series + `}`,
		`{"Version":3}`, "{\"\u017feries\":[{\"PATH\":\"/a\",\"Points\":[[1,2,3]]}]}", `{"ver_sion":9}`,
		`{"x":{"y":[1,{"z":null}]},"series":[{"x":[[]],"path":"/a","points":[[1,2,3]]}],"z":"}"}`,
		`{"version":9,"version":2,` + series + `}`,
		`{` + series + `,"series":[{"path":"/b","points":[[2,3,4]]}]}`,
		`{` + series + `,"series":null}`,
		`{"entries":[` + entry + `],"entries":[]}`,
		`{"entries":[` + entry + `],"entries":[` + entry + `]}`,
		`{"series":[{"path":"/x","path":"/a","points":[[1,2,3]],"points":[[4,5,6]]}]}`,
		`{"series":[{"path":"/a","points":[[1,2,3]]},{"path":"/a","points":[[1,4,5]]}]}`,
		// null, empty, short and long.
		`null`, `{}`, " {} \n\t", `{"version":null,"series":null,"entries":null}`,
		`{"series":[null,{},{"path":null,"points":null},{"path":"/a","points":[]}]}`,
		`{"series":[{"path":"/a","points":[null,[],[1],[1,2,3,4]]}]}`,
		`{"entries":[null,{}]}`, `{"version":-1}`,
		// Trailing data, wrong types, nothing at all.
		``, ` `, `{}x`, `{}{}`, `{}]`, `{},`, `null null`, `[]`, `1`, `"a"`, `true`,
		`{"version":"2"}`, `{"version":2.5}`, `{"entries":{}}`, `{"series":{}}`, `{"series":[1]}`,
		`{"series":[{"path":5}]}`, `{"series":[{"points":{}}]}`, `{"series":[{"points":[[-1,0,0]]}]}`,
		`{"entries":[{"used":-1}]}`, `{"entries":[{"timestamp":"yesterday"}]}`, `{"entries":[[]]}`,
		`{"x":[1,]}`, `{"version":2,}`, `{"series":[,]}`, "\ufeff{}",
		`{"x":` + strings.Repeat("[", 20000) + strings.Repeat("]", 20000) + `}`,
	}
	path := filepath.Join(t.TempDir(), "history.json")
	for _, f := range files {
		assertLoadsAsBefore(t, path, []byte(f))
	}
	// Cut off anywhere, and with any one byte damaged.
	for i := range len(mixedFile) {
		assertLoadsAsBefore(t, path, []byte(mixedFile[:i]))
		for _, c := range []byte("\"{}[],:0x \x00\xff") {
			damaged := []byte(mixedFile)
			damaged[i] = c
			assertLoadsAsBefore(t, path, damaged)
		}
		if t.Failed() {
			t.Fatalf("stopped at byte %d", i)
		}
	}
}

func TestLoadTooLargeIsSetAside(t *testing.T) {
	quietLogs(t)
	path := filepath.Join(t.TempDir(), "history.json")
	if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, maxFileBytes+1); err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(path, tick, 30*day)
	if err != nil {
		t.Fatal(err)
	}
	copies, err := filepath.Glob(path + ".unreadable.*")
	if err != nil || len(copies) != 1 || s.unloaded || s.total != 0 {
		t.Fatalf("copies %v, %v; unloaded %v, %d samples", copies, err, s.unloaded, s.total)
	}
	if info, err := os.Stat(copies[0]); err != nil || info.Size() != maxFileBytes+1 {
		t.Errorf("copy: %v, %v", info, err)
	}
}

// A directory opens but cannot be read: not a matter of its content.
func TestLoadReadErrorLeavesTheFile(t *testing.T) {
	quietLogs(t)
	path := filepath.Join(t.TempDir(), "history.json")
	if err := os.Mkdir(path, 0o750); err != nil {
		t.Fatal(err)
	}
	s, err := NewStore(path, tick, 30*day)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() || !s.unloaded {
		t.Errorf("after load: %v, %v, unloaded %v", info, err, s.unloaded)
	}
}

// Loading takes memory for the samples, not for the bytes of the file. The
// padding is what tells the two apart: a load that holds the file allocates
// more than its size whatever it does next, one that streams only a fraction.
func TestLoadAllocations(t *testing.T) {
	quietLogs(t)
	const n = 2_000
	padding := strings.Repeat(" ", 8<<10)
	var file strings.Builder
	file.WriteString(`{"entries":[`)
	for i := range n {
		if i > 0 {
			file.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&file, `%s{"timestamp":%q,"path":"/export/pvc-%02d","dirName":"pvc","used":%d,"quota":10737418240,"usedPct":12.5}`,
			padding, time.Unix(int64(1_767_225_600+i*16), 0).UTC().Format(time.RFC3339), i%19, 1_000_000_000+i)
	}
	file.WriteString(`]}`)
	s, _ := newClockStore(t, 30*day)
	if err := os.WriteFile(s.filePath, []byte(file.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if err := s.load(); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if s.total != n {
		t.Fatalf("%d samples loaded, want %d", s.total, n)
	}
	allocated := after.TotalAlloc - before.TotalAlloc
	t.Logf("%d bytes allocated for a file of %d", allocated, file.Len())
	if limit := uint64(file.Len()) / 2; allocated > limit {
		t.Errorf("%d bytes allocated, more than %d", allocated, limit)
	}
}
