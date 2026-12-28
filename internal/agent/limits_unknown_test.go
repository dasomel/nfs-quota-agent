package agent

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"

	"github.com/dasomel/nfs-quota-agent/internal/history"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/status"
)

type limitReport struct{ fail *bool }

func (r limitReport) Run(name string, _ ...string) ([]byte, error) {
	switch {
	case name == "df":
		return []byte("Filesystem Type\n/dev/x xfs\n"), nil
	case *r.fail:
		return nil, errors.New("report-broke")
	}
	return []byte("pv 990000 0 1048576\n"), nil
}

// A sample without limits is a gap, not a volume at quota 0.
func TestHistorySkipsASampleWithoutLimits(t *testing.T) {
	base, etc := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "pv"), 0o750); err != nil {
		t.Fatal(err)
	}
	fail := false
	defer quota.SetCommandRunnerForTesting(limitReport{&fail})()
	a := NewQuotaAgent(nil, base, "/exports", "p")
	a.projectsFile, a.projidFile = filepath.Join(etc, "projects"), filepath.Join(etc, "projid")
	store, err := history.NewStore(filepath.Join(etc, "history.json"), time.Minute, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	a.historyStore = store
	logs := captureLog(t)
	points := func() int {
		return len(store.Query(filepath.Join(base, "pv"), time.Time{}, time.Now().Add(time.Hour)))
	}
	a.recordHistory()
	fail = true
	a.recordHistory() // report command failed
	a.recordHistory() // and again
	fail = false
	if err := os.Mkdir(a.projidFile, 0o750); err != nil {
		t.Fatal(err)
	}
	a.recordHistory() // mapping unreadable
	if got := points(); got != 1 {
		t.Fatalf("%d samples, want only the one with limits", got)
	}
	if err := os.Remove(a.projidFile); err != nil {
		t.Fatal(err)
	}
	a.recordHistory()
	if got := points(); got != 2 {
		t.Errorf("%d samples after recovery, want 2", got)
	}
	a.recordHistory()
	// Said once per change, not on every tick: the two failures above are one.
	for msg, want := range map[string]int{"Skipping the history sample": 1, "History samples are recorded again": 1} {
		if got := strings.Count(logs.String(), msg); got != want {
			t.Errorf("%q logged %d times, want %d:\n%s", msg, got, want, logs)
		}
	}
	fail = true
	a.recordHistory()
	if got := strings.Count(logs.String(), "Skipping the history sample"); got != 2 {
		t.Errorf("a new outage was logged %d times in all, want 2", got)
	}
}

// #324 item 1: a mapping file that cannot be read for a moment neither clears
// the state nor repeats the event.
func TestUsageEvent_UnreadableMappingKeepsState(t *testing.T) {
	f := newUsageEventFixture()
	base, etc := t.TempDir(), t.TempDir()
	dir := filepath.Join(base, "pv")
	if err := os.Mkdir(dir, 0o750); err != nil {
		t.Fatal(err)
	}
	projects, projid := filepath.Join(etc, "projects"), filepath.Join(etc, "projid")
	f.name("pv")
	snap := f.a.volumeSnapshot.Load()
	snap.objects = map[string]*v1.PersistentVolume{dir: snap.objects["/e/pv"]}
	write := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mapped := func() {
		write(projects, "7:"+dir+"\n")
		write(projid, "pv:7\n")
	}
	fail := false
	defer quota.SetCommandRunnerForTesting(limitReport{&fail})()
	collect := func() []string {
		sample := status.CollectUsage(base, projects, projid)
		f.now = f.now.Add(2 * time.Minute)
		sample.At = f.now
		f.a.publishUsageSample(sample)
		got := []string{}
		for _, e := range f.rec.Events[f.seen:] {
			got = append(got, e.PVName+" "+string(e.Reason))
		}
		f.seen = len(f.rec.Events)
		return got
	}
	mapped()
	if got := collect(); !reflect.DeepEqual(got, []string{"pv QuotaNearLimit"}) {
		t.Fatalf("first sample: %q", got)
	}
	if err := os.Remove(projects); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(projects, 0o750); err != nil {
		t.Fatal(err)
	}
	collect()
	if err := os.Remove(projects); err != nil {
		t.Fatal(err)
	}
	mapped()
	if got := collect(); len(got) != 0 {
		t.Errorf("after recovery: %q, want no repeat", got)
	}
}
