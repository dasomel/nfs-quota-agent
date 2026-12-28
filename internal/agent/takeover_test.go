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
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/ui"
)

func (f *enforceFixture) addPV(t *testing.T, name, rel string, gi int64, change ...func(*v1.PersistentVolume)) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(f.a.nfsBasePath, rel), 0o755); err != nil {
		t.Fatal(err)
	}
	pv := newBoundPV(name, "/exports/"+rel, gi)
	for _, c := range change {
		c(pv)
	}
	if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), pv, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (f *enforceFixture) deletePV(t *testing.T, name string) {
	t.Helper()
	if err := f.client.CoreV1().PersistentVolumes().Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (f *enforceFixture) mappings(t *testing.T) string {
	t.Helper()
	var all strings.Builder
	for _, path := range []string{f.a.projectsFile, f.a.projidFile} {
		data, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		all.Write(data)
		all.WriteString("--\n")
	}
	return all.String()
}

// mapped is the mapping content with exactly one volume per path.
func (f *enforceFixture) mapped(volumes ...string) (projects, projid []string) {
	for _, v := range volumes {
		name, rel, _ := strings.Cut(v, "@")
		project := f.a.getProjectName(newBoundPV(name, "/x", 1))
		id := f.a.hashProjectName(project)
		projects = append(projects, fmt.Sprintf("%d:%s", id, filepath.Join(f.a.nfsBasePath, rel)))
		projid = append(projid, fmt.Sprintf("%s:%d", project, id))
	}
	return projects, projid
}

func (f *enforceFixture) wantMappings(t *testing.T, volumes ...string) {
	t.Helper()
	got := f.mappings(t)
	projects, projid := f.mapped(volumes...)
	for _, line := range append(projects, projid...) {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("missing %q in\n%s", line, got)
		}
	}
	if n := strings.Count(got, ":"); n != 2*len(volumes) {
		t.Errorf("want only %v, got\n%s", volumes, got)
	}
}

func (f *enforceFixture) limitOf(volume string) int64 {
	f.state.mu.Lock()
	defer f.state.mu.Unlock()
	return f.state.applied[fmt.Sprint(f.a.hashProjectName(f.a.getProjectName(newBoundPV(volume, "/x", 1))))]
}

func (f *enforceFixture) statusOf(t *testing.T, name, status, reason string) {
	t.Helper()
	got := f.pv(t, name).Annotations
	if got[AnnotationQuotaStatus] != status || got[AnnotationQuotaStatusReason] != reason {
		t.Errorf("%s: status = %q %q, want %q %q", name, got[AnnotationQuotaStatus], got[AnnotationQuotaStatusReason], status, reason)
	}
}

// A PVC deleted and created again under a stable subDir: new PV name, same path.
func TestTakeover_RecreatedPVC(t *testing.T) {
	for name, pruned := range map[string]bool{"after the old PV was pruned": true, "before": false} {
		t.Run(name, func(t *testing.T) {
			f := newEnforceFixture(t, quota.FSTypeXFS)
			f.addPV(t, "pvc-1111", "ns/data", 2)
			f.sync(t)
			f.deletePV(t, "pvc-1111")
			if pruned {
				f.sync(t)
				if err := os.RemoveAll(filepath.Join(f.a.nfsBasePath, "ns/data")); err != nil {
					t.Fatal(err)
				}
			}
			f.addPV(t, "pvc-2222", "ns/data", 2)
			applies := f.applyCalls()
			f.sync(t)
			f.statusOf(t, "pvc-2222", QuotaStatusApplied, "")
			if got := f.limitOf("pvc-2222"); got != 2*oneGi {
				t.Errorf("limit = %d", got)
			}
			if f.applyCalls() == applies {
				t.Errorf("claimed applied without applying")
			}
			f.wantMappings(t, "pvc-2222@ns/data")
		})
	}
}

func TestTakeover_Ext4(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeExt4)
	f.addPV(t, "pvc-1111", "ns/data", 2)
	f.sync(t)
	f.deletePV(t, "pvc-1111")
	f.sync(t)
	f.addPV(t, "pvc-2222", "ns/data", 2)
	f.runner.calls = nil
	f.sync(t)
	f.statusOf(t, "pvc-2222", QuotaStatusApplied, "")
	f.wantMappings(t, "pvc-2222@ns/data")
	recursive := false
	for _, c := range f.runner.callsSnapshot() {
		recursive = recursive || c.name == "chattr" && c.args[0] == "-R"
	}
	if !recursive {
		t.Errorf("retained files not moved into the new project")
	}
}

// A static PV recreated at another path keeps its name.
func TestTakeover_SameNameNewPath(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.addPV(t, "static", "old", 2)
	f.sync(t)
	f.deletePV(t, "static")
	f.addPV(t, "static", "new", 2)
	f.sync(t)
	f.statusOf(t, "static", QuotaStatusApplied, "")
	f.wantMappings(t, "static@new")
}

func TestTakeover_ReleasedPVDoesNotHoldItsPath(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.addPV(t, "pvc-1111", "ns/data", 2)
	f.sync(t)
	pv := f.pv(t, "pvc-1111")
	pv.Status.Phase = v1.VolumeReleased
	if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.addPV(t, "pvc-2222", "ns/data", 2)
	f.sync(t)
	f.statusOf(t, "pvc-2222", QuotaStatusApplied, "")
}

// Two live PVs on one path are a conflict: the same one stays applied and the
// same one failed, whatever their sizes, pass after pass.
func TestTakeover_TwoLivePVsDoNotFlipFlop(t *testing.T) {
	for name, gi := range map[string]int64{"same size": 2, "other size": 3} {
		t.Run(name, func(t *testing.T) {
			f := newEnforceFixture(t, quota.FSTypeXFS)
			f.addPV(t, "pvc-1111", "ns/data", 2)
			f.sync(t)
			before := f.mappings(t)
			applies := f.applyCalls()
			f.addPV(t, "pvc-2222", "ns/data", gi)
			f.sync(t)
			updates := f.pvUpdates()
			f.sync(t)
			f.sync(t)
			f.statusOf(t, "pvc-1111", QuotaStatusApplied, "")
			f.statusOf(t, "pvc-2222", QuotaStatusFailed, v1alpha1.ReasonEnforcementFailed)
			if f.mappings(t) != before {
				t.Errorf("mappings changed:\n%s", f.mappings(t))
			}
			if f.applyCalls() != applies || f.pvUpdates() != updates {
				t.Errorf("applies %d->%d, updates %d->%d", applies, f.applyCalls(), updates, f.pvUpdates())
			}
		})
	}
}

// The old owner's project name is still in use elsewhere.
func TestTakeover_RefusedWhileTheProjectNameIsLive(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	named := func(pv *v1.PersistentVolume) { pv.Annotations = map[string]string{AnnotationProjectName: "pv_shared"} }
	f.addPV(t, "first", "ns/data", 2, named)
	f.sync(t)
	f.deletePV(t, "first")
	f.sync(t)
	f.addPV(t, "other", "elsewhere", 2, named)
	f.addPV(t, "new", "ns/data", 2)
	before := f.mappings(t)
	_ = f.a.ensureQuota(context.Background(), f.pv(t, "new"), 0)
	f.statusOf(t, "new", QuotaStatusFailed, v1alpha1.ReasonEnforcementFailed)
	if f.mappings(t) != before {
		t.Errorf("mappings changed:\n%s", f.mappings(t))
	}
}

func TestTakeover_RefusedWithoutCertainty(t *testing.T) {
	setup := func(t *testing.T) (*enforceFixture, string) {
		f := newEnforceFixture(t, quota.FSTypeXFS)
		f.addPV(t, "pvc-1111", "ns/data", 2)
		f.sync(t)
		f.deletePV(t, "pvc-1111")
		f.sync(t)
		f.addPV(t, "pvc-2222", "ns/data", 2)
		return f, f.mappings(t)
	}
	t.Run("PV list fails", func(t *testing.T) {
		f, before := setup(t)
		lists := 0
		f.client.PrependReactor("list", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
			// The first list is the overlap check's; the takeover's fails.
			if lists++; lists == 1 {
				return false, nil, nil
			}
			return true, nil, errors.New("apiserver down")
		})
		err := f.a.ensureQuota(context.Background(), f.pv(t, "pvc-2222"), 0)
		if !errors.Is(err, quota.ErrProjectConflict) || f.mappings(t) != before {
			t.Errorf("err = %v\n%s", err, f.mappings(t))
		}
	})
	t.Run("standby", func(t *testing.T) {
		f, before := setup(t)
		f.a.SetHAActiveFile(filepath.Join(t.TempDir(), "absent"))
		id := f.a.hashProjectName("pv_pvc_2222")
		err := f.a.retireStaleMapping(context.Background(), f.pv(t, "pvc-2222"), filepath.Join(f.a.nfsBasePath, "ns/data"), "pv_pvc_2222", id, 2*oneGi, false, nil)
		if !errors.Is(err, ErrHAStandby) || f.mappings(t) != before {
			t.Errorf("err = %v\n%s", err, f.mappings(t))
		}
	})
}

// Retained data larger than the new volume is refused as before, with the old
// limit and mapping left in place.
func TestTakeover_ShrinkGuard(t *testing.T) {
	for name, restart := range map[string]bool{"old limit known": false, "old limit not known": true} {
		t.Run(name, func(t *testing.T) {
			f := newEnforceFixture(t, quota.FSTypeXFS)
			// The startup snapshot predates the volume, so it cannot help.
			f.a.primed = restart
			f.addPV(t, "pvc-1111", "ns/data", 2)
			f.sync(t)
			f.deletePV(t, "pvc-1111")
			if restart {
				f.sync(t)
			}
			f.state.setUsedBytes(3 * oneGi / 2)
			before := f.mappings(t)
			f.addPV(t, "pvc-2222", "ns/data", 1)
			applies := f.applyCalls()
			f.sync(t)
			f.sync(t)
			f.statusOf(t, "pvc-2222", QuotaStatusFailed, v1alpha1.ReasonUnsafeShrinkRejected)
			if f.applyCalls() != applies || f.mappings(t) != before || f.limitOf("pvc-1111") != 2*oneGi {
				t.Errorf("touched: applies %d->%d limit %d\n%s", applies, f.applyCalls(), f.limitOf("pvc-1111"), f.mappings(t))
			}
		})
	}
}

// The same PV name at a new path shares its project ID with what the old
// directory still holds.
func TestTakeover_ShrinkGuardAtTheOldPath(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.a.primed = true
	f.addPV(t, "static", "old", 2)
	f.sync(t)
	f.deletePV(t, "static")
	f.sync(t)
	f.state.setUsedBytes(3 * oneGi / 2)
	f.addPV(t, "static", "new", 1)
	f.sync(t)
	f.statusOf(t, "static", QuotaStatusFailed, v1alpha1.ReasonUnsafeShrinkRejected)
	f.wantMappings(t, "static@old")
}

func TestTakeover_RefusedWhenUsageCannotBeRead(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	on := false
	f.failOn("report -p -b /", &on, "", errors.New("exit status 1"))
	f.addPV(t, "pvc-1111", "ns/data", 2)
	f.sync(t)
	f.deletePV(t, "pvc-1111")
	f.sync(t)
	before := f.mappings(t)
	f.addPV(t, "pvc-2222", "ns/data", 2)
	on = true
	f.sync(t)
	f.statusOf(t, "pvc-2222", QuotaStatusFailed, v1alpha1.ReasonEnforcementFailed)
	if f.mappings(t) != before {
		t.Errorf("mappings changed:\n%s", f.mappings(t))
	}
}

// A crash after the path line was removed leaves the old name line alone.
func TestTakeover_ResumesAfterCrash(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	_, projid := f.mapped("pvc-1111@ns/data")
	writeEmptyProjectMappings(t, f.a)
	if err := os.WriteFile(f.a.projidFile, []byte(projid[0]+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.addPV(t, "pvc-2222", "ns/data", 2)
	f.sync(t)
	f.statusOf(t, "pvc-2222", QuotaStatusApplied, "")
}

// Entries that may be an administrator's, which no PV list could show as used.
func TestTakeover_RefusedForEntriesThatMayNotBeOurs(t *testing.T) {
	const id = "4000000000"
	for name, tc := range map[string]struct{ projects, projid, rule string }{
		"a second directory":     {id + ":/srv/admin\n" + id + ":%s\n", "pv_old:" + id + "\n", "more than one path"},
		"a second name":          {id + ":%s\n", "pv_old:" + id + "\nbackup:" + id + "\n", "more than one name"},
		"no name":                {id + ":%s\n", "", "no name"},
		"a name we never derive": {id + ":%s\n", "backup:" + id + "\n", "nfs.io/project-name"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEnforceFixture(t, quota.FSTypeXFS)
			f.addPV(t, "pvc-2222", "ns/data", 2)
			path := filepath.Join(f.a.nfsBasePath, "ns/data")
			for file, content := range map[string]string{f.a.projectsFile: fmt.Sprintf(tc.projects, path), f.a.projidFile: tc.projid} {
				if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			before := f.mappings(t)
			err := f.a.ensureQuota(context.Background(), f.pv(t, "pvc-2222"), 0)
			if err == nil || !strings.Contains(err.Error(), tc.rule) {
				t.Errorf("err = %v, want the rule %q", err, tc.rule)
			}
			f.statusOf(t, "pvc-2222", QuotaStatusFailed, v1alpha1.ReasonEnforcementFailed)
			if f.mappings(t) != before {
				t.Errorf("mappings changed:\n%s", f.mappings(t))
			}
		})
	}
}

// An unknown policy keeps the limit found on the path, also across a takeover.
func TestTakeover_UnknownPolicyKeepsTheFoundLimit(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.sync(t)
	h.failPolicies = true
	h.deletePV(t, "pv1")
	h.restart(t)
	h.addPV(t, "pv2", "pv1", 2)
	h.sync(t)
	h.statusOf(t, "pv2", QuotaStatusFailed, v1alpha1.ReasonPolicyUnavailable)
	if got := h.limitOf("pv2"); got != oneGi {
		t.Errorf("limit = %d", got)
	}
	h.wantMappings(t, "pv2@pv1")
}

// Orphan removal rewrites the same files.
func TestTakeover_OrphanRemovalHoldsTheMappingLock(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.addPV(t, "gone", "gone", 2)
	f.sync(t)
	f.deletePV(t, "gone")
	before := f.mappings(t)
	dir := filepath.Join(f.a.nfsBasePath, "gone")
	f.a.mu.Lock()
	done := make(chan error)
	go func() { done <- f.a.RemoveOrphan(ui.OrphanInfo{Path: dir, DirName: "gone"}) }()
	time.Sleep(100 * time.Millisecond)
	if f.mappings(t) != before {
		t.Errorf("rewritten while the lock was held")
	}
	f.a.mu.Unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The live limit of an ext4 volume is read through real repquota output.
func TestLiveLimit_Ext4Banners(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeExt4)
	inner := f.runner.fn
	rows := ""
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if name == "repquota" {
			return []byte("*** Report for project quotas on device /dev/loop3\n" +
				"Block grace time: 7days; Inode grace time: 7days\n" +
				"                        Block limits                File limits\n" +
				"Project         used    soft    hard  grace    used  soft  hard  grace\n" +
				"----------------------------------------------------------------------\n" +
				"#0        --      20       0       0              2     0     0       \n" + rows), nil
		}
		return inner(name, args...)
	}
	path := filepath.Join(f.a.nfsBasePath, "vol")
	read := func() (int64, bool) { return f.a.liveLimit(path, nil) }
	if got, ok := read(); !ok || got != 0 {
		t.Errorf("fresh node = %d, %v", got, ok)
	}
	rows = "pv-e2e    --       4       0  102400              1     0     0       \n"
	if _, ok := read(); ok {
		t.Errorf("a limit no mapping places must be unknown")
	}
	for file, line := range map[string]string{f.a.projectsFile: "5:" + path + "\n", f.a.projidFile: "pv-e2e:5\n"} {
		if err := os.WriteFile(file, []byte(line), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if got, ok := read(); !ok || got != 100<<20 {
		t.Errorf("mapped = %d, %v", got, ok)
	}
}

// Data that exactly fills the new volume is not a shrink below usage.
func TestTakeover_ExactlyFullIsAllowed(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.a.primed = true
	f.addPV(t, "pvc-1111", "ns/data", 2)
	f.sync(t)
	f.deletePV(t, "pvc-1111")
	f.sync(t)
	f.state.setUsedBytes(oneGi)
	f.addPV(t, "pvc-2222", "ns/data", 1)
	f.sync(t)
	f.statusOf(t, "pvc-2222", QuotaStatusApplied, "")
}

// A static PV moving onto, or away from, a path another live PV uses.
func TestTakeover_SameNameRefusedByALivePVOnEitherPath(t *testing.T) {
	for name, occupied := range map[string]string{"at the new path": "new", "at the old path": "old"} {
		t.Run(name, func(t *testing.T) {
			f := newEnforceFixture(t, quota.FSTypeXFS)
			f.addPV(t, "static", "old", 2)
			f.sync(t)
			f.deletePV(t, "static")
			f.sync(t)
			before := f.mappings(t)
			f.addPV(t, "neighbour", occupied, 2)
			f.addPV(t, "static", "new", 2)
			_ = f.a.ensureQuota(context.Background(), f.pv(t, "static"), 0)
			f.statusOf(t, "static", QuotaStatusFailed, v1alpha1.ReasonEnforcementFailed)
			if f.mappings(t) != before {
				t.Errorf("mappings changed:\n%s", f.mappings(t))
			}
		})
	}
}

// Re-applying the limit found on the path is not guarded, takeover included.
func TestTakeover_UnknownPolicyOverUsage(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.sync(t)
	h.failPolicies = true
	h.deletePV(t, "pv1")
	h.restart(t)
	h.state.setUsedBytes(3 * oneGi / 2)
	h.addPV(t, "pv2", "pv1", 2)
	h.sync(t)
	h.wantMappings(t, "pv2@pv1")
}
