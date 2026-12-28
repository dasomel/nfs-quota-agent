package agent

import (
	"fmt"
	"reflect"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/status"
)

const usageLimit = 1 << 30

type usageEventFixture struct {
	a   *QuotaAgent
	rec *events.Fake
	now time.Time
	// seen is how many recorded events earlier steps have consumed.
	seen int
}

// newUsageEventFixture names one directory /e/<pv> for each PV. The fake
// recorder de-duplicates like the real one with a 30s sync interval.
func newUsageEventFixture(pvs ...string) *usageEventFixture {
	f := &usageEventFixture{
		a:   NewQuotaAgent(fake.NewSimpleClientset(), "/e", "/exports", "p"),
		rec: events.NewFake(time.Minute),
		now: time.Unix(1700000000, 0),
	}
	f.rec.Now = func() time.Time { return f.now }
	f.a.SetEventRecorder(f.rec)
	f.name(pvs...)
	return f
}

func (f *usageEventFixture) name(pvs ...string) {
	snap := &volumeSnapshot{objects: map[string]*v1.PersistentVolume{}}
	for _, name := range pvs {
		snap.objects["/e/"+name] = &v1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: name}}
	}
	f.a.volumeSnapshot.Store(snap)
}

// sample publishes one sample, two minutes after the last, and returns the
// events it produced as "pv reason".
func (f *usageEventFixture) sample(dirs ...status.DirUsage) []string {
	f.now = f.now.Add(2 * time.Minute)
	f.a.publishUsageSample(&status.UsageSample{At: f.now, Dirs: dirs})
	got := []string{}
	for _, e := range f.rec.Events[f.seen:] {
		got = append(got, e.PVName+" "+string(e.Reason))
	}
	f.seen = len(f.rec.Events)
	return got
}

func at(pv string, pct float64) status.DirUsage {
	return status.DirUsage{Path: "/e/" + pv, Quota: usageLimit, QuotaPct: pct}
}

func (f *usageEventFixture) steps(t *testing.T, steps []struct {
	pct  float64
	want string
}) {
	t.Helper()
	for i, step := range steps {
		want := []string{}
		if step.want != "" {
			want = []string{"pv " + step.want}
		}
		if got := f.sample(at("pv", step.pct)); !reflect.DeepEqual(got, want) {
			t.Errorf("step %d at %v%%: events %q, want %q", i, step.pct, got, want)
		}
	}
}

func TestUsageEvent_Transitions(t *testing.T) {
	newUsageEventFixture("pv").steps(t, []struct {
		pct  float64
		want string
	}{
		{50, ""},
		{90, ""}, // the alert is above 90, not at it
		{90.1, "QuotaNearLimit"},
		{95, ""},
		{99.9, ""},
		{100, "QuotaExceeded"},
		{101, ""},
		{95, ""}, // still announced as exceeded
		{100, ""},
		{85, ""}, // the margin itself does not re-arm
		{91, ""},
		{84.9, ""},
		{91, "QuotaNearLimit"},
		{84.9, ""},
		{100, "QuotaExceeded"}, // straight past both: the higher one only
		{100, ""},
		{91, ""},
	})
}

func TestUsageEvent_Messages(t *testing.T) {
	f := newUsageEventFixture("pv")
	f.sample(at("pv", 93.7))
	f.sample(at("pv", 104.2))
	want := []events.Recorded{
		{PVName: "pv", EventType: events.TypeNormal, Reason: events.QuotaNearLimit,
			Message: "Usage is above 90% of the quota limit of 1.0 GiB"},
		{PVName: "pv", EventType: events.TypeWarning, Reason: events.QuotaExceeded,
			Message: "Usage has reached the quota limit of 1.0 GiB"},
	}
	if !reflect.DeepEqual(f.rec.Events, want) {
		t.Errorf("events = %+v", f.rec.Events)
	}
}

func TestUsageEvent_RepeatsAfterPeriod(t *testing.T) {
	f := newUsageEventFixture("pv")
	start := f.now
	wantAt := func(after time.Duration, pct float64, want ...string) {
		t.Helper()
		f.now = start.Add(after - 2*time.Minute)
		if got := f.sample(at("pv", pct)); !reflect.DeepEqual(got, append([]string{}, want...)) {
			t.Errorf("after %v at %v%%: %q, want %q", after, pct, got, want)
		}
	}
	const near, over = "pv QuotaNearLimit", "pv QuotaExceeded"
	wantAt(time.Hour, 100, over)
	wantAt(25*time.Hour-time.Second, 100)
	wantAt(25*time.Hour, 100, over)
	// Under the thresholds but not re-armed: no message would be true.
	wantAt(50*time.Hour, 88)
	// The repeat says what is so now, and returning to the limit is not news.
	wantAt(50*time.Hour+time.Minute, 95, near)
	// The last QuotaExceeded is over a period old: a full volume is said so,
	// not left at "above 90".
	wantAt(50*time.Hour+2*time.Minute, 100, over)
	wantAt(51*time.Hour, 95)
	wantAt(52*time.Hour, 100)
}

// Entering exceeded from near is announced unless it was within the period.
func TestUsageEvent_ReexceedingAfterANearRepeat(t *testing.T) {
	f := newUsageEventFixture("pv")
	start := f.now
	const near, over = "pv QuotaNearLimit", "pv QuotaExceeded"
	for _, step := range []struct {
		after time.Duration
		pct   float64
		want  []string
	}{
		{0, 100, []string{over}},
		{24*time.Hour - time.Minute, 100, []string{}},
		{25 * time.Hour, 95, []string{near}},
		{25*time.Hour + time.Minute, 100, []string{over}},
		{25*time.Hour + 2*time.Minute, 95, []string{}},
		{25*time.Hour + 3*time.Minute, 100, []string{}},
		{49*time.Hour + time.Minute - time.Second, 100, []string{}},
		{49*time.Hour + time.Minute, 100, []string{over}},
	} {
		f.now = start.Add(step.after - 2*time.Minute)
		if got := f.sample(at("pv", step.pct)); !reflect.DeepEqual(got, step.want) {
			t.Errorf("after %v at %v%%: %q, want %q", step.after, step.pct, got, step.want)
		}
	}
}

// A volume whose limit was removed is forgotten, after two samples that say so:
// one can be a mapping file being rewritten or a report cut short.
func TestUsageEvent_RemovedLimitIsForgotten(t *testing.T) {
	const gone, failed, full = "gone", "failed", "full"
	for _, tc := range []struct {
		name  string
		steps []string
		again bool
	}{
		{"one sample", []string{gone}, false},
		{"two samples", []string{gone, gone}, true},
		{"one each side of a limit", []string{gone, full, gone}, false},
		{"one failed report", []string{failed}, false},
		{"failed reports do not count", []string{gone, failed, failed}, false},
		{"nor reset the count", []string{gone, failed, gone}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUsageEventFixture("pv")
			f.sample(at("pv", 100))
			noLimit := status.DirUsage{Path: "/e/pv", Used: usageLimit}
			for _, step := range tc.steps {
				switch step {
				case gone:
					f.sample(noLimit)
				case failed:
					f.a.publishUsageSample(&status.UsageSample{At: f.now, Dirs: []status.DirUsage{noLimit}, ReportFailed: true})
				case full:
					f.sample(at("pv", 100))
				}
			}
			want := []string{}
			if tc.again {
				want = []string{"pv QuotaExceeded"}
			}
			if got := f.sample(at("pv", 100)); !reflect.DeepEqual(got, want) {
				t.Errorf("after the limit is back: %q, want %q", got, want)
			}
		})
	}
}

// Another PV of the same name is forgotten at once, limit or not.
func TestUsageEvent_ReplacedVolumeWithoutALimitIsForgotten(t *testing.T) {
	f := newUsageEventFixture("pv")
	f.sample(at("pv", 100))
	f.a.volumeSnapshot.Load().objects["/e/pv"].UID = "second"
	f.sample(status.DirUsage{Path: "/e/pv"})
	if n := len(f.a.usageEventStates); n != 0 {
		t.Errorf("%d states kept for the old PV", n)
	}
}

func TestUsageEvent_NoneWithoutAManagedPVOrALimit(t *testing.T) {
	f := newUsageEventFixture("pv")
	if got := f.sample(at("stray", 120)); len(got) != 0 {
		t.Errorf("events for a directory with no PV: %q", got)
	}
	f.sample(at("pv", 95))
	// A failed quota report shows no limit: it must not re-arm.
	f.a.publishUsageSample(&status.UsageSample{At: f.now, Dirs: []status.DirUsage{{Path: "/e/pv"}}, ReportFailed: true})
	if got := f.sample(at("pv", 95)); len(got) != 0 {
		t.Errorf("announced again after a sample without a limit: %q", got)
	}
}

// A PV that stopped naming the directory, or another of the same name, starts
// afresh.
func TestUsageEvent_ForgetsReplacedVolumes(t *testing.T) {
	f := newUsageEventFixture("pv")
	f.sample(at("pv", 95))
	f.name()
	f.sample(at("pv", 95))
	if n := len(f.a.usageEventStates); n != 0 {
		t.Errorf("%d states kept for unnamed PVs", n)
	}
	f.name("pv")
	if got := f.sample(at("pv", 95)); len(got) != 1 {
		t.Errorf("after the PV came back: %q", got)
	}
	f.a.volumeSnapshot.Load().objects["/e/pv"].UID = "second"
	if got := f.sample(at("pv", 95)); len(got) != 1 {
		t.Errorf("for a recreated PV: %q", got)
	}
}

func TestUsageEvent_StandbyIsSilentAndStartsAfresh(t *testing.T) {
	f := newUsageEventFixture("pv")
	f.sample(at("pv", 95))
	f.a.SetHAActiveFile("/nonexistent/active")
	if got := f.sample(at("pv", 120)); len(got) != 0 {
		t.Errorf("standby events: %q", got)
	}
	f.a.SetHAActiveFile("")
	if got := f.sample(at("pv", 95)); len(got) != 1 {
		t.Errorf("after becoming active again: %q", got)
	}
}

// With events off the recorder discards everything and nothing reaches the API.
func TestUsageEvent_Disabled(t *testing.T) {
	f := newUsageEventFixture("pv")
	client := fake.NewSimpleClientset()
	f.a.client, f.a.eventRecorder = client, events.NewNoop()
	f.sample(at("pv", 120))
	if n := len(client.Actions()); n != 0 {
		t.Errorf("%d API calls", n)
	}
}

// Many volumes over a limit at start-up are announced over several samples,
// exceeded ones first.
func TestUsageEvent_BurstIsCapped(t *testing.T) {
	var names []string
	var dirs []status.DirUsage
	for i := range 120 {
		name := fmt.Sprintf("pv-%03d", i)
		names = append(names, name)
		pct := 95.0
		if i >= 110 {
			pct = 100
		}
		dirs = append(dirs, at(name, pct))
	}
	f := newUsageEventFixture(names...)
	first := f.sample(dirs...)
	if len(first) != 50 || first[0] != "pv-110 QuotaExceeded" || first[10] != "pv-000 QuotaNearLimit" {
		t.Fatalf("first sample: %d events %q", len(first), first)
	}
	for _, want := range []int{50, 20, 0} {
		if got := f.sample(dirs...); len(got) != want {
			t.Errorf("%d events, want %d", len(got), want)
		}
	}
}

// The sync's names are what the events are about: the Bound PV of a re-used
// directory, on the object the sync listed.
func TestUsageEvent_FollowsTheSyncSnapshot(t *testing.T) {
	f := newEnforceFixture(t, "xfs")
	rec := events.NewFake(time.Minute)
	f.a.SetEventRecorder(rec)
	f.mkdir(t, "reused", "stray")
	f.createPV(t, released(claimedPV("a-old", "/exports/reused", "tenant-old", "old")))
	bound := claimedPV("b-new", "/exports/reused", "tenant-new", "new")
	bound.UID = "uid-new"
	f.createPV(t, bound)
	f.sync(t)

	full := func(rel string) status.DirUsage {
		return status.DirUsage{Path: f.a.nfsBasePath + "/" + rel, Quota: usageLimit, QuotaPct: 100}
	}
	f.a.publishUsageSample(&status.UsageSample{At: time.Now(), Dirs: []status.DirUsage{full("reused"), full("stray")}})
	if rec.Count("b-new", events.QuotaExceeded) != 1 || rec.Count("a-old", events.QuotaExceeded) != 0 {
		t.Errorf("events = %+v", rec.Events)
	}
	if got := f.a.volumeSnapshot.Load().objects[f.a.nfsBasePath+"/reused"]; got.UID != "uid-new" {
		t.Errorf("event object = %+v", got.ObjectMeta)
	}
}
