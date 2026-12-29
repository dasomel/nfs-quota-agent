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

package agent

import (
	"context"
	"errors"
	"os"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/ui"
)

// restarted is volume pv-a after it was limited to 4 MiB, with data bytes in
// its directory, and the agent was restarted: a new process whose start-up
// snapshot holds that limit.
type restarted struct {
	a      *QuotaAgent
	client *fake.Clientset
	state  *xfsQuotaState
	pv     *v1.PersistentVolume
	path   string
}

func newRestarted(t *testing.T, data int) *restarted {
	t.Helper()
	runner, state := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)
	state.setUsedBytes(int64(data))

	base := t.TempDir()
	pv, path := brownfieldPV(t, base, "pv-a", 4*mib, int64(data))
	pv.UID = "uid-a"
	client := fake.NewSimpleClientset(pv)
	stateDir := t.TempDir()
	first := newTestAgentWithDirs(client, base, stateDir)
	first.fsType = "xfs"
	first.SetProcessAllNFS(true)
	writeEmptyProjectMappings(t, first)
	if err := first.syncAllQuotas(context.Background()); err != nil {
		t.Fatalf("first run: %v", err)
	}

	a := newTestAgentWithDirs(client, base, stateDir)
	a.fsType = "xfs"
	a.SetProcessAllNFS(true)
	a.primeAppliedQuotasFromDiskOnce()
	if _, ok := a.priorEnforcedFromDisk[path]; !ok {
		t.Fatalf("start-up snapshot holds no limit for %s", path)
	}
	keptTags(t, a, runner)
	f := &restarted{a: a, client: client, state: state, path: path}
	f.pv = f.get(t, "pv-a")
	f.sync(t)
	return f
}

func (f *restarted) get(t *testing.T, name string) *v1.PersistentVolume {
	t.Helper()
	pv, err := f.client.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return pv
}

func (f *restarted) sync(t *testing.T) {
	t.Helper()
	if err := f.a.syncAllQuotas(context.Background()); err != nil {
		t.Fatalf("sync: %v", err)
	}
}

func (f *restarted) remove(t *testing.T, name string) {
	t.Helper()
	if err := f.client.CoreV1().PersistentVolumes().Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete %s: %v", name, err)
	}
}

// add creates a 1 MiB PV on the same path as pv-a.
func (f *restarted) add(t *testing.T, name string) *v1.PersistentVolume {
	t.Helper()
	pv := withCapacity(f.pv, "uid-"+name+"-new", mib)
	pv.Name, pv.ResourceVersion = name, ""
	if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), pv, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create %s: %v", name, err)
	}
	return pv
}

func (f *restarted) wantApplied(t *testing.T, name string) {
	t.Helper()
	pv := f.get(t, name)
	if got := pv.Annotations[AnnotationQuotaStatus]; got != QuotaStatusApplied {
		t.Fatalf("%s status = %q (%s), want applied", name, got, pv.Annotations[AnnotationQuotaStatusReason])
	}
	if got := f.a.appliedQuotas[f.path]; got.pvName != name || got.enforcedBytes != mib {
		t.Fatalf("applied = %+v, want %s at 1 MiB", got, name)
	}
}

func (f *restarted) wantShrinkRefused(t *testing.T, name string) {
	t.Helper()
	pv := f.get(t, name)
	if got := pv.Annotations[AnnotationQuotaStatusReason]; got != "UnsafeShrinkRejected" {
		t.Fatalf("%s reason = %q (status %q), want UnsafeShrinkRejected", name, got, pv.Annotations[AnnotationQuotaStatus])
	}
}

// emptied is what a removal the agent did not see leaves when the new
// directory gets the old inode number: the same directory, empty, unmapped.
func (f *restarted) emptied(t *testing.T) {
	t.Helper()
	f.state.setUsedBytes(0)
	writeEmptyProjectMappings(t, f.a)
}

// The scenario of #318.
func TestStaleStartupLimitAfterOrphanRemoval(t *testing.T) {
	f := newRestarted(t, 0)
	f.remove(t, "pv-a")
	f.a.forgetAppliedQuotaForPV(f.pv)
	if err := f.a.RemoveOrphan(ui.OrphanInfo{Path: f.path}); err != nil {
		t.Fatalf("remove orphan: %v", err)
	}
	if err := os.Mkdir(f.path, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	f.add(t, "pv-b")
	for range 3 {
		f.sync(t)
	}
	f.wantApplied(t, "pv-b")
}

// Orphan removal alone drops what was recorded for the path.
func TestStaleStartupEntriesDroppedByOrphanRemoval(t *testing.T) {
	f := newRestarted(t, mib/2)
	f.remove(t, "pv-a")
	f.a.priorUsageMeasuredAt[f.path] = f.a.usageNow()
	seenAtStart(t, f.a, f.path, f.a.priorUsageFromDisk[f.path])
	if err := f.a.RemoveOrphan(ui.OrphanInfo{Path: f.path}); err != nil {
		t.Fatalf("remove orphan: %v", err)
	}
	_, limit := f.a.priorEnforcedFromDisk[f.path]
	_, usage := f.a.priorUsageFromDisk[f.path]
	_, at := f.a.priorUsageMeasuredAt[f.path]
	if _, unlimited := f.a.unlimitedAtStart[f.path]; unlimited {
		t.Error("the removed directory still counts as seen at start-up")
	}
	if limit || usage || at {
		t.Fatalf("kept after removal: limit=%v usage=%v measuredAt=%v", limit, usage, at)
	}
}

func TestStaleStartupLimitDroppedOnDeletedEvent(t *testing.T) {
	f := newRestarted(t, 0)
	// Never applied by this process: only the event says it is gone.
	delete(f.a.quotaOwners, "pv-a")
	f.remove(t, "pv-a")
	f.a.forgetAppliedQuotaForPV(f.pv)
	f.emptied(t)
	f.add(t, "pv-b")
	f.sync(t)
	f.wantApplied(t, "pv-b")
}

// The watch missed the deletion and the new PV is already there at the sync.
func TestStaleStartupLimitDroppedOnMissedDeletion(t *testing.T) {
	f := newRestarted(t, 0)
	f.remove(t, "pv-a")
	f.emptied(t)
	f.add(t, "pv-b")
	f.sync(t)
	f.wantApplied(t, "pv-b")
}

// No PV names the path at a sync, and this process never applied the old one.
func TestStaleStartupLimitPrunedWithoutAPV(t *testing.T) {
	f := newRestarted(t, 0)
	delete(f.a.quotaOwners, "pv-a")
	f.remove(t, "pv-a")
	f.sync(t)
	f.emptied(t)
	f.add(t, "pv-b")
	f.sync(t)
	f.wantApplied(t, "pv-b")
}

// The PV stays and its directory is replaced behind the agent's back.
func TestStaleStartupLimitOfRecreatedDirectory(t *testing.T) {
	for name, tc := range map[string]struct {
		data  int
		check func(*testing.T, *restarted)
	}{
		"empty":            {0, func(t *testing.T, f *restarted) { f.wantApplied(t, "pv-a") }},
		"fits the request": {mib / 2, func(t *testing.T, f *restarted) { f.wantApplied(t, "pv-a") }},
		// The start-up snapshot saw less than the request, so this is data
		// that arrived later: applied and reported (integration contract).
		"holds more": {2 * mib, func(t *testing.T, f *restarted) {
			f.wantApplied(t, "pv-a")
			if got := f.a.UsageAboveLimit(); got != 1 {
				t.Fatalf("UsageAboveLimit() = %d, want 1", got)
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRestarted(t, 0)
			recreate(t, f.path, tc.data)
			f.emptied(t)
			f.state.setUsedBytes(int64(tc.data))
			setCapacity(t, f.a, "pv-a", mib)
			delete(f.a.appliedQuotas, f.path) // as after an HA hand-over
			f.sync(t)
			tc.check(t, f)
		})
	}
}

// Recreated holding more than a request the start-up data already exceeded.
func TestStaleStartupLimitRecreatedWithMoreThanRequestIsMeasured(t *testing.T) {
	f := newRestarted(t, 3*mib)
	recreate(t, f.path, 2*mib)
	writeEmptyProjectMappings(t, f.a)
	setCapacity(t, f.a, "pv-a", mib)
	delete(f.a.appliedQuotas, f.path)
	f.sync(t)
	f.wantShrinkRefused(t, "pv-a")
}

// Nothing was removed: the limit in the start-up snapshot still guards, also
// while the PV is Released.
func TestStaleStartupLimitKeptForExistingVolume(t *testing.T) {
	for name, release := range map[string]bool{"bound": false, "released in between": true} {
		t.Run(name, func(t *testing.T) {
			f := newRestarted(t, 0)
			delete(f.a.appliedQuotas, f.path)
			setPhase := func(phase v1.PersistentVolumePhase) {
				pv := f.get(t, "pv-a")
				pv.Status.Phase = phase
				if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
					t.Fatalf("update: %v", err)
				}
			}
			if release {
				setPhase(v1.VolumeReleased)
				f.sync(t)
				delete(f.a.appliedQuotas, f.path)
				setPhase(v1.VolumeBound)
			}
			// Data written after the start: only the recorded limit
			// makes the agent look.
			f.state.setUsedBytes(2 * mib)
			setCapacity(t, f.a, "pv-a", mib)
			err := f.a.ensureQuota(context.Background(), f.get(t, "pv-a"), 0)
			if !errors.Is(err, errUnsafeShrink) {
				t.Fatalf("err = %v, want errUnsafeShrink", err)
			}
		})
	}
}

// A deleted PV's retained data is still guarded for the next one on the path.
func TestStaleStartupLimitRetainedDataStillRefuses(t *testing.T) {
	f := newRestarted(t, 2*mib)
	f.remove(t, "pv-a")
	f.a.forgetAppliedQuotaForPV(f.pv)
	f.add(t, "pv-b")
	f.sync(t)
	f.wantShrinkRefused(t, "pv-b")
}

// A PV recreated under the same name while the watch was down is not served by
// its predecessor's cache entry.
func TestStaleStartupAppliedCacheAfterMissedDeletion(t *testing.T) {
	f := newRestarted(t, 0)
	f.remove(t, "pv-a")
	recreate(t, f.path, 0)
	next := withCapacity(f.pv, "uid-a2", 4*mib)
	next.ResourceVersion = ""
	next.Annotations = map[string]string{}
	if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), next, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create: %v", err)
	}
	f.sync(t)
	if got := f.get(t, "pv-a").Annotations[AnnotationQuotaStatus]; got != QuotaStatusApplied {
		t.Fatalf("status = %q, want applied: the new volume got no limit", got)
	}
}

// Recording a deletion late leaves the cache entry of the PV now on the path,
// which is what refuses its shrink.
func TestStaleStartupMissedDeletionKeepsTheNewVolumesEntry(t *testing.T) {
	f := newRestarted(t, 0)
	f.remove(t, "pv-a")
	next := f.add(t, "pv-b")
	setCapacity(t, f.a, "pv-b", 4*mib)
	next = f.get(t, next.Name)
	if err := f.a.ensureQuota(context.Background(), next, 0); err != nil {
		t.Fatalf("apply pv-b: %v", err)
	}
	f.state.setUsedBytes(2 * mib)
	setCapacity(t, f.a, "pv-b", mib)
	f.sync(t)
	f.wantShrinkRefused(t, "pv-b")
}
