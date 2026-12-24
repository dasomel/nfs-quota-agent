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
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	k8stesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/ui"
)

const hexID = "0123456789abcdef0123456789abcdef"

// A tenant can name directories in their own volume like leftovers. Refusing
// them is not a clean-up attempt.
func TestAudit_RefusedLeftoversAreNotRecorded(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	entries := withAudit(t, f.a)
	f.addPV(t, "vol", "vol", 2)
	f.a.cleanupDryRun = false
	mkdirs(t, filepath.Join(f.a.nfsBasePath, "vol"),
		trashPrefix+hexID, trashPrefix+"x", trashPrefix+hexID+"-2", trashPrefix+strings.ToUpper(hexID))
	for range 5 {
		f.a.cleanupOrphans(context.Background())
	}
	if got := entries(audit.ActionCleanup); len(got) != 0 {
		t.Fatalf("CLEANUP entries for refused directories: %+v", got)
	}
}

// Only the names the agent generates are leftovers.
func TestSweep_OnlyGeneratedNamesAreLeftovers(t *testing.T) {
	generated := trashPrefix + newCorrelationID()
	other := []string{trashPrefix + "abc", trashPrefix + hexID + "0", trashPrefix + strings.ToUpper(hexID)}
	a := orphanAgent(t, append(other, generated)...)
	a.sweepLeftovers()
	if _, err := os.Stat(filepath.Join(a.nfsBasePath, generated)); !os.IsNotExist(err) {
		t.Errorf("leftover kept: %v", err)
	}
	for _, name := range other {
		if _, err := os.Stat(filepath.Join(a.nfsBasePath, name)); err != nil {
			t.Errorf("%s removed: %v", name, err)
		}
	}
}

func TestAudit_RepeatedLeftoverFailureIsRecordedOnce(t *testing.T) {
	a := orphanAgent(t, trashPrefix+hexID)
	entries := withAudit(t, a)
	failing := true
	failRemoval(t, func() bool { return failing })

	for range 4 {
		a.sweepLeftovers()
	}
	got := entries(audit.ActionCleanup)
	if len(got) != 1 || got[0].Success || !strings.Contains(got[0].Error, "injected") {
		t.Fatalf("after repeated failures: %+v", got)
	}
	failing = false
	a.sweepLeftovers()
	a.sweepLeftovers()
	got = entries(audit.ActionCleanup)
	if len(got) != 2 || !got[1].Success {
		t.Fatalf("after success: %+v", got)
	}
}

// readOnly makes rewriting file fail.
func readOnly(t *testing.T, file string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("file modes do not bind root")
	}
	if err := os.Chmod(file, 0o444); err != nil { //nolint:gosec // a test file
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(file, 0o644) }) //nolint:gosec // a test file
}

func TestAudit_FailedMappingRemovalIsRecordedAsFailure(t *testing.T) {
	check := func(t *testing.T, got []audit.Entry, reason string) {
		t.Helper()
		for _, e := range got {
			if e.Reason == reason {
				if e.Success || !strings.Contains(e.Error, "permission denied") {
					t.Fatalf("entry = %+v", e)
				}
				return
			}
		}
		t.Fatalf("no %s entry: %+v", reason, got)
	}
	t.Run("orphan", func(t *testing.T) {
		f, dir := orphanFixture(t)
		entries := withAudit(t, f.a)
		readOnly(t, f.a.projectsFile)
		if err := f.removeOrphan(dir); err != nil {
			t.Fatal(err)
		}
		check(t, entries(audit.ActionDelete), audit.ReasonOrphanRemoved)
	})
	t.Run("takeover", func(t *testing.T) {
		f := newEnforceFixture(t, quota.FSTypeXFS)
		entries := withAudit(t, f.a)
		f.addPV(t, "pvc-1111", "ns/data", 2)
		f.sync(t)
		f.deletePV(t, "pvc-1111")
		f.addPV(t, "pvc-2222", "ns/data", 2)
		readOnly(t, f.a.projectsFile)
		if err := f.a.ensureQuota(context.Background(), f.pv(t, "pvc-2222"), 0); err == nil {
			t.Fatal("takeover succeeded")
		}
		check(t, entries(audit.ActionDelete), audit.ReasonPathTakenOver)
	})
}

func TestAudit_StandbyRecordsNothing(t *testing.T) {
	a := orphanAgent(t, "gone", trashPrefix+hexID)
	path := filepath.Join(t.TempDir(), "audit.log")
	logger, err := audit.NewLogger(audit.Config{Enabled: true, FilePath: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logger.Close() })
	a.SetAuditLogger(logger)
	a.SetHAActiveFile(filepath.Join(t.TempDir(), "absent"))

	if err := a.RemoveOrphan(ui.OrphanInfo{Path: filepath.Join(a.nfsBasePath, "gone"), DirName: "gone"}); err == nil {
		t.Fatal("a standby removed an orphan")
	}
	a.cleanupOrphans(context.Background())
	if got := readAuditEntries(t, path); len(got) != 0 {
		t.Fatalf("standby entries: %+v", got)
	}
}

// A PV recreated under the same name is another volume.
func TestAudit_RecreatedPVIsNotDeletedByTheOldEvent(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	entries := withAudit(t, f.a)
	uid := func(id string) func(*v1.PersistentVolume) {
		return func(pv *v1.PersistentVolume) { pv.UID = types.UID(id) }
	}
	f.addPV(t, "pv1", "ns/a", 2, uid("old"))
	f.sync(t)
	old := f.pv(t, "pv1")
	f.deletePV(t, "pv1")
	f.addPV(t, "pv1", "ns/b", 2, uid("new"))
	f.sync(t)
	f.a.forgetAppliedQuotaForPV(old) // the watch event arriving late
	f.sync(t)

	got := entries(audit.ActionDelete)
	var deleted []audit.Entry
	for _, e := range got {
		if e.Reason == audit.ReasonPVDeleted {
			deleted = append(deleted, e)
		}
	}
	if len(deleted) != 1 || deleted[0].Path != filepath.Join(f.a.nfsBasePath, "ns/a") {
		t.Fatalf("pv_deleted entries = %+v", deleted)
	}
}

// A quota applied while the PVs are being listed is not in the list, and that
// does not make its PV deleted.
func TestAudit_PVAppliedDuringTheListIsNotDeleted(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	entries := withAudit(t, f.a)
	f.client.PrependReactor("list", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
		f.a.mu.Lock()
		defer f.a.mu.Unlock()
		f.a.quotaOwners["late"] = quotaOwner{uid: "late", path: filepath.Join(f.a.nfsBasePath, "late")}
		return false, nil, nil
	})
	f.sync(t)
	if got := entries(audit.ActionDelete); len(got) != 0 {
		t.Fatalf("DELETE entries = %+v", got)
	}
}

// stuckWriter blocks every write until released.
type stuckWriter struct{ started, release chan struct{} }

func (w *stuckWriter) Write(p []byte) (int, error) {
	select {
	case w.started <- struct{}{}:
	default:
	}
	<-w.release
	return len(p), nil
}

// A slow audit disk must not stop quotas from being applied.
func TestAudit_DeletionEntriesAreWrittenOutsideTheLock(t *testing.T) {
	for name, remove := range map[string]func(f *enforceFixture, gone *v1.PersistentVolume, dir string){
		"watch": func(f *enforceFixture, gone *v1.PersistentVolume, _ string) { f.a.forgetAppliedQuotaForPV(gone) },
		"sync":  func(f *enforceFixture, _ *v1.PersistentVolume, _ string) { _ = f.a.syncAllQuotas(context.Background()) },
		"orphan": func(f *enforceFixture, _ *v1.PersistentVolume, dir string) {
			f.a.quotaOwners = map[string]quotaOwner{}
			_ = f.removeOrphan(dir)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEnforceFixture(t, quota.FSTypeXFS)
			f.addPV(t, "gone", "gone", 2)
			f.addPV(t, "stays", "stays", 2)
			f.sync(t)
			gone, stays := f.pv(t, "gone"), f.pv(t, "stays")
			f.deletePV(t, "gone")
			w := &stuckWriter{started: make(chan struct{}, 1), release: make(chan struct{})}
			f.a.SetAuditLogger(audit.NewWriterLogger(w))

			removed := make(chan struct{})
			go func() {
				defer close(removed)
				remove(f, gone, filepath.Join(f.a.nfsBasePath, "gone"))
			}()
			defer func() { close(w.release); <-removed }()
			select {
			case <-w.started:
			case <-time.After(5 * time.Second):
				t.Fatal("no entry written")
			}

			applied := make(chan error, 1)
			go func() { applied <- f.a.ensureQuota(context.Background(), stays, 0) }()
			select {
			case err := <-applied:
				if err != nil {
					t.Error(err)
				}
			case <-time.After(2 * time.Second):
				t.Error("ensureQuota waits for the audit write")
			}
		})
	}
}
