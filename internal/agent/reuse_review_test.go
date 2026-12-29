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
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/ui"
)

// orphanFixture has one removable orphan, "gone", with its mapping.
func orphanFixture(t *testing.T) (f *enforceFixture, dir string) {
	t.Helper()
	f = newEnforceFixture(t, quota.FSTypeXFS)
	f.addPV(t, "gone", "gone", 2)
	f.sync(t)
	f.deletePV(t, "gone")
	dir = filepath.Join(f.a.nfsBasePath, "gone")
	writeFile(t, filepath.Join(dir, "data"), 10)
	return f, dir
}

func writeFile(t *testing.T, path string, size int) {
	t.Helper()
	if err := os.WriteFile(path, bytes.Repeat([]byte{1}, size), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f *enforceFixture) removeOrphan(dir string) error {
	return f.a.RemoveOrphan(ui.OrphanInfo{Path: dir, DirName: filepath.Base(dir)})
}

func leftovers(t *testing.T, base string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(base, trashPrefix+"*"))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// A PV that appears while removal waits for the lock keeps its data and mapping.
func TestRemoveOrphan_ChecksUnderTheLock(t *testing.T) {
	f, dir := orphanFixture(t)
	before := f.mappings(t)
	f.a.mu.Lock()
	done := make(chan error)
	go func() { done <- f.removeOrphan(dir) }()
	time.Sleep(100 * time.Millisecond)
	f.addPV(t, "back", "gone", 2)
	f.a.mu.Unlock()
	if err := <-done; !errors.Is(err, ErrOrphanProtected) {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "data")); err != nil {
		t.Errorf("data removed: %v", err)
	}
	if f.mappings(t) != before {
		t.Errorf("mapping removed:\n%s", f.mappings(t))
	}
}

// The slow deletion runs without the lock, on a path no apply can reach.
func TestRemoveOrphan_DeletesOutsideTheLock(t *testing.T) {
	f, dir := orphanFixture(t)
	previous := removeTree
	t.Cleanup(func() { removeTree = previous })
	removeTree = func(base, path string) error {
		if !f.a.mu.TryLock() {
			t.Errorf("deleting under the lock")
		} else {
			f.a.mu.Unlock()
		}
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("orphan still at its path")
		}
		return errors.New("interrupted")
	}
	if err := f.removeOrphan(dir); err == nil {
		t.Errorf("failure not reported")
	}
	if len(leftovers(t, f.a.nfsBasePath)) != 1 {
		t.Fatalf("leftovers = %v", leftovers(t, f.a.nfsBasePath))
	}
	removeTree = previous

	// Left alone by a dry run and a standby, removed by the next cleanup.
	f.a.cleanupDryRun = true
	f.a.cleanupOrphans(context.Background())
	f.a.cleanupDryRun = false
	f.a.SetHAActiveFile(filepath.Join(t.TempDir(), "absent"))
	f.a.cleanupOrphans(context.Background())
	if len(leftovers(t, f.a.nfsBasePath)) != 1 {
		t.Errorf("removed by a dry run or standby")
	}
	f.a.SetHAActiveFile("")
	f.a.cleanupOrphans(context.Background())
	if got := leftovers(t, f.a.nfsBasePath); len(got) != 0 {
		t.Errorf("leftovers = %v", got)
	}
}

func TestRemoveOrphan_LeftoverBelowANamespace(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.addPV(t, "live", "ns/live", 2)
	old := filepath.Join(f.a.nfsBasePath, "ns", newTrashName())
	if err := os.Mkdir(old, 0o755); err != nil {
		t.Fatal(err)
	}
	f.a.cleanupDryRun = false
	f.a.cleanupOrphans(context.Background())
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("leftover kept")
	}
}

func TestRemoveOrphan_RenameFailure(t *testing.T) {
	for name, tc := range map[string]struct {
		cause   error
		removed bool
	}{
		"mount point is left alone":         {syscall.EBUSY, false},
		"project boundary deletes in place": {syscall.EXDEV, true},
	} {
		t.Run(name, func(t *testing.T) {
			f, dir := orphanFixture(t)
			before := f.mappings(t)
			previous := renameInRoot
			t.Cleanup(func() { renameInRoot = previous })
			renameInRoot = func(*os.Root, string, string) error { return &os.LinkError{Op: "rename", Err: tc.cause} }
			err := f.removeOrphan(dir)
			_, statErr := os.Stat(dir)
			if removed := os.IsNotExist(statErr); removed != tc.removed || (err == nil) != tc.removed {
				t.Errorf("removed = %v, err = %v", removed, err)
			}
			if unchanged := f.mappings(t) == before; unchanged == tc.removed {
				t.Errorf("mapping unchanged = %v", unchanged)
			}
		})
	}
}

func capacity(bytes int64) func(*v1.PersistentVolume) {
	return func(pv *v1.PersistentVolume) {
		pv.Spec.Capacity = v1.ResourceList{v1.ResourceStorage: *resource.NewQuantity(bytes, resource.BinarySI)}
	}
}

// recreated deletes pvc-1111 and leaves ns/data mapped with no usage row, as
// ext4 does for a project that holds nothing.
func recreated(t *testing.T, fsType string) (f *enforceFixture, dir string) {
	t.Helper()
	f = newEnforceFixture(t, fsType)
	f.a.primed = true
	f.addPV(t, "pvc-1111", "ns/data", 2)
	f.sync(t)
	f.deletePV(t, "pvc-1111")
	f.sync(t)
	dir = filepath.Join(f.a.nfsBasePath, "ns/data")
	previous := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		out, err := previous(name, args...)
		old := "#" + strings.TrimSpace(strings.Split(f.oldID, ":")[0])
		// Only with -v is a project that uses nothing listed, with its limit.
		if name == "repquota" && !slices.Contains(args, "-v") {
			var kept []string
			for _, line := range strings.Split(string(out), "\n") {
				if !strings.HasPrefix(line, old+" ") {
					kept = append(kept, line)
				}
			}
			out = []byte(strings.Join(kept, "\n"))
		}
		return out, err
	}
	projects, _ := f.mapped("pvc-1111@ns/data")
	f.oldID = projects[0]
	return f, dir
}

func TestTakeover_NoUsageRow(t *testing.T) {
	t.Run("empty directory is taken over", func(t *testing.T) {
		f, _ := recreated(t, quota.FSTypeExt4)
		f.addPV(t, "pvc-2222", "ns/data", 1)
		f.sync(t)
		f.statusOf(t, "pvc-2222", QuotaStatusApplied, "")
	})
	t.Run("data that does not fit is refused", func(t *testing.T) {
		f, dir := recreated(t, quota.FSTypeExt4)
		writeFile(t, filepath.Join(dir, "data"), 64<<10)
		before := f.mappings(t)
		f.addPV(t, "pvc-2222", "ns/data", 1, capacity(8<<10))
		f.sync(t)
		f.statusOf(t, "pvc-2222", QuotaStatusFailed, v1alpha1.ReasonUnsafeShrinkRejected)
		if f.mappings(t) != before {
			t.Errorf("mappings changed")
		}
	})
	t.Run("unreadable directory is refused", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root reads anything")
		}
		f, dir := recreated(t, quota.FSTypeExt4)
		locked := filepath.Join(dir, "locked")
		if err := os.Mkdir(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		before := f.mappings(t)
		f.addPV(t, "pvc-2222", "ns/data", 1)
		f.sync(t)
		f.statusOf(t, "pvc-2222", QuotaStatusFailed, v1alpha1.ReasonUnsafeShrinkRejected)
		if f.mappings(t) != before {
			t.Errorf("mappings changed")
		}
	})
	// Only the name line is in the way, so the claim has no path.
	t.Run("claim without a path", func(t *testing.T) {
		f := newEnforceFixture(t, quota.FSTypeXFS)
		f.a.primed = true
		writeEmptyProjectMappings(t, f.a)
		id := f.a.hashProjectName("pv_pvc_2222")
		if err := os.WriteFile(f.a.projidFile, []byte(fmt.Sprintf("pv_pvc_2222:%d\n", id+1)), 0o644); err != nil {
			t.Fatal(err)
		}
		f.addPV(t, "pvc-2222", "ns/data", 1, capacity(8<<10))
		writeFile(t, filepath.Join(f.a.nfsBasePath, "ns/data", "data"), 64<<10)
		path := filepath.Join(f.a.nfsBasePath, "ns/data")
		// Under another project's limit: without one nothing is measured (D52).
		t.Cleanup(quota.SetProjectIDReaderForTesting(func(string) (uint32, error) { return 4242, nil }))
		if _, err := f.runner.Run("xfs_quota", "-x", "-c", "limit -p bhard=100k 4242", "/"); err != nil {
			t.Fatal(err)
		}
		walked := f.a.measureUsage(context.Background(), path, time.Minute)
		walked.uid = f.pv(t, "pvc-2222").UID
		err := f.a.retireStaleMapping(context.Background(), f.pv(t, "pvc-2222"), path, "pv_pvc_2222", id, 8<<10, false, &walked)
		if !errors.Is(err, errUnsafeShrink) {
			t.Errorf("err = %v", err)
		}
	})
}

// The fresh list has to show the very PV being applied, still on this path.
func TestTakeover_SelfMustBeTheListedPV(t *testing.T) {
	for name, change := range map[string]func(*testing.T, *enforceFixture, *v1.PersistentVolume){
		"recreated under the same name": func(_ *testing.T, _ *enforceFixture, pv *v1.PersistentVolume) { pv.UID = "old-uid" },
		"deleted since":                 func(t *testing.T, f *enforceFixture, _ *v1.PersistentVolume) { f.deletePV(t, "pvc-2222") },
		"moved since": func(t *testing.T, f *enforceFixture, _ *v1.PersistentVolume) {
			f.updateListed(t, func(pv *v1.PersistentVolume) { pv.Spec.NFS.Path = "/exports/moved" })
		},
		"no longer managed": func(_ *testing.T, f *enforceFixture, _ *v1.PersistentVolume) {
			f.a.SetProcessAllNFS(false)
		},
		"released since": func(t *testing.T, f *enforceFixture, _ *v1.PersistentVolume) {
			f.updateListed(t, func(pv *v1.PersistentVolume) { pv.Status.Phase = v1.VolumeReleased })
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := recreated(t, quota.FSTypeXFS)
			f.addPV(t, "pvc-2222", "ns/data", 2)
			before := f.mappings(t)
			pv := f.pv(t, "pvc-2222")
			change(t, f, pv)
			err := f.a.ensureQuota(context.Background(), pv, 0)
			if !errors.Is(err, quota.ErrProjectConflict) || f.mappings(t) != before {
				t.Errorf("err = %v\n%s", err, f.mappings(t))
			}
		})
	}
}

func (f *enforceFixture) updateListed(t *testing.T, change func(*v1.PersistentVolume)) {
	t.Helper()
	pv := f.pv(t, "pvc-2222")
	change(pv)
	if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// What was cached for a retired path says nothing any more.
func TestTakeover_RetiredPathsAreNoProof(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.addPV(t, "static", "old", 2)
	f.sync(t)
	f.deletePV(t, "static")
	f.addPV(t, "static", "new", 2)
	if err := f.a.ensureQuota(context.Background(), f.pv(t, "static"), 0); err != nil {
		t.Fatal(err)
	}
	entry := f.a.appliedQuotas[filepath.Join(f.a.nfsBasePath, "old")]
	if entry.pvName != "" || !entry.reapply || entry.enforcedBytes != 2*oneGi {
		t.Errorf("entry = %+v", entry)
	}
}

// A file without a final newline must not have the next entry glued on.
func TestTakeover_FilesWithoutFinalNewline(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.addPV(t, "live", "ns/live", 2)
	f.addPV(t, "pvc-1111", "ns/data", 2)
	f.sync(t)
	for _, path := range []string{f.a.projectsFile, f.a.projidFile} {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, int64(len(bytes.TrimRight(data, "\n")))); err != nil {
			t.Fatal(err)
		}
	}
	f.deletePV(t, "pvc-1111")
	f.sync(t)
	f.addPV(t, "pvc-2222", "ns/data", 2)
	f.sync(t)
	f.statusOf(t, "pvc-2222", QuotaStatusApplied, "")
	f.wantMappings(t, "live@ns/live", "pvc-2222@ns/data")
}

// fakeBtrfs answers for one subvolume, a, and counts limit commands.
func (f *enforceFixture) fakeBtrfs() (limits *int) {
	limits = new(int)
	f.runner.fn = func(_ string, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		switch {
		case strings.HasPrefix(joined, "qgroup limit"):
			*limits++
		case strings.HasPrefix(joined, "qgroup show -re") && *limits > 0:
			return []byte("0/256 1 1 2147483648 none a\n"), nil
		}
		return nil, nil
	}
	return limits
}

// btrfs has no projects: two PVs of one size share a path. Each is applied
// once, and later passes do nothing.
func TestTakeover_BtrfsSharedPathIsNotReapplied(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeBtrfs, "a")
	limits := f.fakeBtrfs()
	f.sync(t)
	f.addPV(t, "b", "a", 2)
	for pass := 0; pass < 4; pass++ {
		f.sync(t)
		if *limits != 2 {
			t.Fatalf("pass %d: limit commands = %d, want one per PV", pass, *limits)
		}
	}
	for _, name := range []string{"a", "b"} {
		if got := f.status(t, name); got != QuotaStatusApplied {
			t.Errorf("status of %s = %q, want applied", name, got)
		}
	}
}

// Whatever an administrator named, only what the agent could have written goes.
func TestTakeover_RefusedForForeignIDsAndPaths(t *testing.T) {
	for name, tc := range map[string]struct {
		path func(f *enforceFixture) string
		id   func(f *enforceFixture) uint32
		rule string
	}{
		"an ID the name does not derive": {
			func(f *enforceFixture) string { return filepath.Join(f.a.nfsBasePath, "admin") },
			func(*enforceFixture) uint32 { return 42 }, "not one this agent derives",
		},
		"a directory outside the base": {
			func(*enforceFixture) string { return "/srv/admin" },
			func(f *enforceFixture) uint32 { return f.a.hashProjectName("pv_data") }, "not inside",
		},
		"the base itself": {
			func(f *enforceFixture) string { return f.a.nfsBasePath },
			func(f *enforceFixture) uint32 { return f.a.hashProjectName("pv_data") }, "not inside",
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEnforceFixture(t, quota.FSTypeXFS)
			f.addPV(t, "data", "ns/data", 2)
			for file, line := range map[string]string{
				f.a.projectsFile: fmt.Sprintf("%d:%s\n", tc.id(f), tc.path(f)),
				f.a.projidFile:   fmt.Sprintf("pv_data:%d\n", tc.id(f)),
			} {
				if err := os.WriteFile(file, []byte(line), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			before := f.mappings(t)
			err := f.a.ensureQuota(context.Background(), f.pv(t, "data"), 0)
			if err == nil || !strings.Contains(err.Error(), tc.rule) {
				t.Errorf("err = %v, want the rule %q", err, tc.rule)
			}
			if f.mappings(t) != before {
				t.Errorf("mappings changed:\n%s", f.mappings(t))
			}
		})
	}
}

func TestDerivedProjectID(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	hash := a.hashProjectName("pv_x")
	for id, want := range map[uint32]bool{hash: true, hash + maxProjectIDProbe - 1: true, hash + maxProjectIDProbe: false, hash - 1: false} {
		if got := a.derivedProjectID("pv_x", fmt.Sprint(id)); got != want {
			t.Errorf("derived(hash%+d) = %v", int64(id)-int64(hash), got)
		}
	}
}

// Bound means in use, whether or not this agent manages the PV.
func TestTakeover_UnmanagedBoundPVHoldsItsPath(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.addPV(t, "static", "ns/data", 2)
	f.sync(t)
	f.a.SetProcessAllNFS(false)
	f.addPV(t, "managed", "ns/data", 3, func(pv *v1.PersistentVolume) {
		pv.Annotations = map[string]string{"pv.kubernetes.io/provisioned-by": f.a.provisionerName}
	})
	before := f.mappings(t)
	f.sync(t)
	f.statusOf(t, "managed", QuotaStatusFailed, v1alpha1.ReasonEnforcementFailed)
	if f.mappings(t) != before {
		t.Errorf("mappings changed:\n%s", f.mappings(t))
	}
}

// Removing a directory that is already gone still drops its mapping.
func TestRemoveOrphan_AlreadyGone(t *testing.T) {
	f, dir := orphanFixture(t)
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := f.removeOrphan(dir); err != nil {
		t.Fatal(err)
	}
	if got := f.mappings(t); got != "--\n--\n" {
		t.Errorf("mappings = %q", got)
	}
}

// A PV may really use a directory named like a leftover.
func TestRemoveOrphan_SweepSparesALiveVolume(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	name := newTrashName()
	f.addPV(t, "odd", name, 2)
	f.a.cleanupDryRun = false
	f.a.cleanupOrphans(context.Background())
	if _, err := os.Stat(filepath.Join(f.a.nfsBasePath, name)); err != nil {
		t.Errorf("removed: %v", err)
	}
}

// The path is free as soon as the orphan is set aside, so a directory created
// there while the old tree is still being deleted, or after that failed, has
// its own grace period.
func TestRemoveOrphan_RecreatedDuringDeletionGetsItsGracePeriod(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.orphanGracePeriod = time.Hour
	dir := filepath.Join(a.nfsBasePath, "ns", "data")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	a.orphanLastSeen[dir] = time.Now().Add(-2 * time.Hour)
	orphans := a.findOrphans(context.Background())
	if len(orphans) != 1 || !orphans[0].CanDelete {
		t.Fatalf("setup: %+v", orphans)
	}

	original := removeTree
	t.Cleanup(func() { removeTree = original })
	removeTree = func(string, string) error {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Error(err)
		}
		if again := a.findOrphans(context.Background()); len(again) != 1 || again[0].CanDelete {
			t.Errorf("during deletion: %+v, want one orphan inside its grace period", again)
		}
		return errors.New("simulated failure")
	}
	if err := a.RemoveOrphan(orphans[0]); err == nil {
		t.Error("RemoveOrphan hid the failed deletion")
	}
	if again := a.findOrphans(context.Background()); len(again) != 1 || again[0].CanDelete {
		t.Errorf("after a failed deletion: %+v, want one orphan inside its grace period", again)
	}
}

// A PV that takes over a path between two passes finds the previous PV's cache
// entry with the same size and, on btrfs or with a shared project name, the
// same project. It must still be applied and told so, once.
func TestTakeover_NewPVIsNotHiddenByThePreviousOnesEntry(t *testing.T) {
	for _, tc := range []struct {
		name, fsType, project string
	}{
		{"btrfs", quota.FSTypeBtrfs, ""},
		{"xfs with a shared project name", quota.FSTypeXFS, "team"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEnforceFixture(t, tc.fsType, "a")
			commands := f.applyCalls
			if tc.fsType == quota.FSTypeBtrfs {
				limits := f.fakeBtrfs()
				commands = func() int { return *limits }
			}
			ctx := context.Background()
			pvs := f.client.CoreV1().PersistentVolumes()
			annotate := func(pv *v1.PersistentVolume) {
				if tc.project != "" {
					pv.Annotations = map[string]string{AnnotationProjectName: tc.project}
				}
			}
			old := f.pv(t, "a")
			annotate(old)
			if _, err := pvs.Update(ctx, old, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			f.sync(t)

			old = f.pv(t, "a")
			old.Status.Phase = v1.VolumeReleased
			if _, err := pvs.Update(ctx, old, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			next := newBoundPV("b", "/exports/a", 2)
			annotate(next)
			if _, err := pvs.Create(ctx, next, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			f.sync(t)
			if got := f.status(t, "b"); got != QuotaStatusApplied {
				t.Fatalf("status of the new PV = %q, want applied", got)
			}

			before, updates := commands(), f.pvUpdates()
			f.sync(t)
			f.sync(t)
			if commands() != before || f.pvUpdates() != updates {
				t.Errorf("not settled: %d more commands, %d more updates", commands()-before, f.pvUpdates()-updates)
			}
		})
	}
}
