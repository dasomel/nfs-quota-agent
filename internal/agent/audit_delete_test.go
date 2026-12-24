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
	"path/filepath"
	"strings"
	"sync"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/ui"
)

// withAudit attaches a file-backed audit logger and returns a reader of the
// entries with the given action.
func withAudit(t *testing.T, a *QuotaAgent) func(audit.Action) []audit.Entry {
	t.Helper()
	path := filepath.Join(t.TempDir(), "audit.log")
	logger, err := audit.NewLogger(audit.Config{Enabled: true, FilePath: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = logger.Close() })
	a.SetAuditLogger(logger)
	return func(action audit.Action) []audit.Entry {
		var out []audit.Entry
		for _, e := range readAuditEntries(t, path) {
			if e.Action == action {
				out = append(out, e)
			}
		}
		return out
	}
}

func TestAudit_PVDeletionRecordedOnce(t *testing.T) {
	watch := func(f *enforceFixture, pv *v1.PersistentVolume) { f.a.forgetAppliedQuotaForPV(pv) }
	for name, run := range map[string]func(*testing.T, *enforceFixture, *v1.PersistentVolume){
		"watch only": func(_ *testing.T, f *enforceFixture, pv *v1.PersistentVolume) { watch(f, pv) },
		"sync only":  func(t *testing.T, f *enforceFixture, _ *v1.PersistentVolume) { f.sync(t); f.sync(t) },
		"watch then sync": func(t *testing.T, f *enforceFixture, pv *v1.PersistentVolume) {
			watch(f, pv)
			f.sync(t)
		},
		"sync then watch": func(t *testing.T, f *enforceFixture, pv *v1.PersistentVolume) {
			f.sync(t)
			watch(f, pv)
		},
		"concurrent": func(t *testing.T, f *enforceFixture, pv *v1.PersistentVolume) {
			var wg sync.WaitGroup
			wg.Add(2)
			go func() { defer wg.Done(); watch(f, pv) }()
			go func() { defer wg.Done(); f.sync(t) }()
			wg.Wait()
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEnforceFixture(t, quota.FSTypeXFS)
			entries := withAudit(t, f.a)
			f.addPV(t, "pvc-1111", "ns/data", 2)
			f.sync(t)
			pv := f.pv(t, "pvc-1111")
			f.deletePV(t, "pvc-1111")
			run(t, f, pv)

			got := entries(audit.ActionDelete)
			if len(got) != 1 {
				t.Fatalf("DELETE entries = %d, want 1: %+v", len(got), got)
			}
			e := got[0]
			project := f.a.getProjectName(pv)
			if e.PVName != "pvc-1111" || e.Path != filepath.Join(f.a.nfsBasePath, "ns/data") ||
				e.ProjectName != project || e.ProjectID != f.a.hashProjectName(project) || !e.Success {
				t.Errorf("entry = %+v", e)
			}
			if e.Reason != audit.ReasonPVDeleted {
				t.Errorf("reason = %q", e.Reason)
			}
		})
	}
}

// A Released PV still exists: nothing was removed.
func TestAudit_ReleasedPVIsNotADeletion(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	entries := withAudit(t, f.a)
	f.addPV(t, "pvc-1111", "ns/data", 2)
	f.sync(t)
	pv := f.pv(t, "pvc-1111")
	pv.Status.Phase = v1.VolumeReleased
	if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	if got := entries(audit.ActionDelete); len(got) != 0 {
		t.Fatalf("DELETE entries while the PV exists: %+v", got)
	}
	f.deletePV(t, "pvc-1111")
	f.sync(t)
	f.sync(t)
	if got := entries(audit.ActionDelete); len(got) != 1 {
		t.Fatalf("DELETE entries = %d, want 1", len(got))
	}
}

func TestAudit_PathTakenOverRecordsRetiredProject(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	entries := withAudit(t, f.a)
	f.addPV(t, "pvc-1111", "ns/data", 2)
	f.sync(t)
	old := f.a.getProjectName(f.pv(t, "pvc-1111"))
	f.deletePV(t, "pvc-1111")
	f.addPV(t, "pvc-2222", "ns/data", 2)
	f.sync(t)

	var taken []audit.Entry
	for _, e := range entries(audit.ActionDelete) {
		if e.Reason == audit.ReasonPathTakenOver {
			taken = append(taken, e)
		}
	}
	if len(taken) != 1 {
		t.Fatalf("path-taken-over entries = %d, want 1: %+v", len(taken), taken)
	}
	e := taken[0]
	if e.ProjectName != old || e.ProjectID != f.a.hashProjectName(old) || e.ReplacedByPV != "pvc-2222" ||
		e.Path != filepath.Join(f.a.nfsBasePath, "ns/data") || !e.Success {
		t.Errorf("entry = %+v", e)
	}
}

// orphanAgent returns an agent with eligible orphan directories.
func orphanAgent(t *testing.T, dirs ...string) *QuotaAgent {
	t.Helper()
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.fsType = quota.FSTypeXFS
	a.orphanGracePeriod = 0
	a.cleanupDryRun = false
	mkdirs(t, a.nfsBasePath, dirs...)
	writeEmptyProjectMappings(t, a)
	return a
}

// failRemoval makes removal of any tree fail for which match is true.
func failRemoval(t *testing.T, match func() bool) {
	t.Helper()
	orig := removeTree
	t.Cleanup(func() { removeTree = orig })
	removeTree = func(base, path string) error {
		if match() {
			return errors.New("directory not empty: injected")
		}
		return orig(base, path)
	}
}

func TestAudit_FailedCleanupIsRecordedAsFailure(t *testing.T) {
	a := orphanAgent(t, "gone")
	entries := withAudit(t, a)
	failRemoval(t, func() bool { return true })

	dir := filepath.Join(a.nfsBasePath, "gone")
	if err := a.RemoveOrphan(ui.OrphanInfo{Path: dir, DirName: "gone"}); err == nil {
		t.Fatal("RemoveOrphan succeeded")
	}
	got := entries(audit.ActionCleanup)
	if len(got) != 1 || got[0].Success || got[0].Path != dir || !strings.Contains(got[0].Error, "injected") {
		t.Fatalf("CLEANUP entries = %+v", got)
	}
}

func TestAudit_PartialBatchCleanup(t *testing.T) {
	a := orphanAgent(t, "a", "b")
	entries := withAudit(t, a)
	calls := 0
	failRemoval(t, func() bool { calls++; return calls == 1 })

	a.cleanupOrphans(context.Background())

	got := entries(audit.ActionCleanup)
	if len(got) != 2 || got[0].Success == got[1].Success {
		t.Fatalf("want one failed and one successful CLEANUP entry: %+v", got)
	}
}

func TestAudit_OrphanRemovalRecordsMappingRemoval(t *testing.T) {
	a := orphanAgent(t, "gone")
	entries := withAudit(t, a)
	dir := filepath.Join(a.nfsBasePath, "gone")
	if err := os.WriteFile(a.projectsFile, []byte("7:"+dir+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(a.projidFile, []byte("pv_gone:7\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	a.cleanupOrphans(context.Background())

	del := entries(audit.ActionDelete)
	if len(del) != 1 || del[0].Path != dir || del[0].ProjectName != "pv_gone" || del[0].ProjectID != 7 ||
		del[0].Reason != audit.ReasonOrphanRemoved || !del[0].Success {
		t.Fatalf("DELETE entries = %+v", del)
	}
	if got := entries(audit.ActionCleanup); len(got) != 1 || !got[0].Success {
		t.Fatalf("CLEANUP entries = %+v", got)
	}
}

func TestAudit_SweptLeftoverIsRecorded(t *testing.T) {
	a := orphanAgent(t, trashPrefix+hexID)
	entries := withAudit(t, a)

	a.sweepLeftovers()

	got := entries(audit.ActionCleanup)
	if len(got) != 1 || !got[0].Success || got[0].Path != filepath.Join(a.nfsBasePath, trashPrefix+hexID) {
		t.Fatalf("CLEANUP entries = %+v", got)
	}
}
