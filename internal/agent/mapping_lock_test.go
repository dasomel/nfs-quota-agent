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
	"syscall"
	"testing"
	"time"

	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/ui"
)

// holdMappingLock takes a's lock as another process would and returns the
// release.
func holdMappingLock(t *testing.T, a *QuotaAgent) (release func()) {
	t.Helper()
	f, err := os.OpenFile(filepath.Join(a.stateDir, "mapping-files.lock"), os.O_RDWR|os.O_CREATE, 0600)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	return func() { _ = f.Close() }
}

func shortLockTimeout(t *testing.T) {
	t.Helper()
	t.Cleanup(quota.SetMappingLockTimeoutForTesting(50 * time.Millisecond))
}

func writeFiles(t *testing.T, contents map[string]string) {
	t.Helper()
	for path, content := range contents {
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

func wantFiles(t *testing.T, contents map[string]string) {
	t.Helper()
	for path, want := range contents {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Errorf("%s = %q (%v), want %q", filepath.Base(path), got, err, want)
		}
	}
}

// Starting on a file another process left empty mid-rewrite, without
// recovering it, would let the next removal overwrite the good backup.
func TestRun_FailsWhileTheMappingFilesAreLocked(t *testing.T) {
	for _, truncated := range []string{"projects", "projid"} {
		t.Run(truncated, func(t *testing.T) {
			shortLockTimeout(t)
			f := newEnforceFixture(t, quota.FSTypeXFS)
			a := f.a
			good := map[string]string{a.projectsFile: "12:/d/a\n", a.projidFile: "pv_a:12\n"}
			path := map[string]string{"projects": a.projectsFile, "projid": a.projidFile}[truncated]
			backup := filepath.Join(a.stateDir, truncated+".pending")
			files := map[string]string{a.projectsFile: good[a.projectsFile], a.projidFile: good[a.projidFile], backup: good[path]}
			files[path] = ""
			writeFiles(t, files)
			release := holdMappingLock(t, a)

			// Ends the sync loop of an agent that wrongly starts.
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			if err := a.Run(ctx); !errors.Is(err, quota.ErrMappingFilesLocked) {
				t.Fatalf("Run = %v, want ErrMappingFilesLocked", err)
			}
			wantFiles(t, files)

			release()
			if err := a.loadProjects(); err != nil {
				t.Fatal(err)
			}
			wantFiles(t, good)
			wantFiles(t, map[string]string{filepath.Join(a.stateDir, truncated+".prev"): good[path]})
		})
	}
}

func TestApplyQuota_TakesTheMappingLock(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		t.Run(fsType, func(t *testing.T) {
			shortLockTimeout(t)
			runner := &fakeRunner{}
			withFakeRunner(t, runner)
			a := newTestAgent(t, fake.NewSimpleClientset())
			a.fsType = fsType
			files := map[string]string{a.projectsFile: "12:/d/a\n", a.projidFile: "pv_a:12\n"}
			writeFiles(t, files)
			holdMappingLock(t, a)

			err := a.applyQuota(filepath.Join(a.nfsBasePath, "b"), "pv_b", 13, oneGi)
			if !errors.Is(err, quota.ErrMappingFilesLocked) {
				t.Errorf("applyQuota = %v, want ErrMappingFilesLocked", err)
			}
			wantFiles(t, files)
			if calls := runner.callsSnapshot(); len(calls) != 0 {
				t.Errorf("ran %v", calls)
			}
		})
	}
}

func TestRemoveQuotaForPath_TakesTheMappingLock(t *testing.T) {
	shortLockTimeout(t)
	a := newTestAgent(t, fake.NewSimpleClientset())
	files := map[string]string{a.projectsFile: "12:/d/a\n", a.projidFile: "pv_a:12\n"}
	writeFiles(t, files)
	holdMappingLock(t, a)

	if err := a.removeQuotaForPath("/d/a"); !errors.Is(err, quota.ErrMappingFilesLocked) {
		t.Errorf("removeQuotaForPath = %v, want ErrMappingFilesLocked", err)
	}
	wantFiles(t, files)
}

// The ID cannot be read without the lock, so the failure is recorded without one.
func TestRemoveOrphan_LockTimeoutIsAuditedAndKeepsTheLines(t *testing.T) {
	shortLockTimeout(t)
	a := orphanAgent(t, "gone")
	entries := withAudit(t, a)
	dir := filepath.Join(a.nfsBasePath, "gone")
	files := map[string]string{a.projectsFile: "12:" + dir + "\n", a.projidFile: "pv_a:12\n"}
	writeFiles(t, files)
	holdMappingLock(t, a)

	if err := a.RemoveOrphan(ui.OrphanInfo{Path: dir, DirName: "gone"}); err != nil {
		t.Fatal(err)
	}
	wantFiles(t, files)
	got := entries(audit.ActionDelete)
	if len(got) != 1 || got[0].Success || got[0].Path != dir || got[0].ProjectID != 0 || got[0].ProjectName != "" ||
		got[0].Reason != audit.ReasonOrphanRemoved || got[0].Error == "" {
		t.Errorf("DELETE entries = %+v", got)
	}
}

// Another process's in-place rewrite leaves projects empty for a moment, which
// must not read as "the path has no project".
func TestRemoveOrphan_ResolvesTheProjectUnderTheLock(t *testing.T) {
	a := orphanAgent(t, "gone")
	entries := withAudit(t, a)
	dir := filepath.Join(a.nfsBasePath, "gone")
	writeFiles(t, map[string]string{a.projectsFile: "", a.projidFile: "pv_a:12\n"})
	release := holdMappingLock(t, a)

	done := make(chan error, 1)
	go func() { done <- a.RemoveOrphan(ui.OrphanInfo{Path: dir, DirName: "gone"}) }()
	// Long enough for a lookup made without the lock to have happened.
	time.Sleep(200 * time.Millisecond)
	writeFiles(t, map[string]string{a.projectsFile: "12:" + dir + "\n"})
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	wantFiles(t, map[string]string{a.projectsFile: "", a.projidFile: ""})
	got := entries(audit.ActionDelete)
	if len(got) != 1 || !got[0].Success || got[0].ProjectID != 12 || got[0].ProjectName != "pv_a" {
		t.Errorf("DELETE entries = %+v", got)
	}
}

func TestTakeover_TakesTheMappingLock(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.addPV(t, "pvc-1111", "ns/data", 2)
	f.sync(t)
	f.deletePV(t, "pvc-1111")
	f.sync(t)
	f.addPV(t, "pvc-2222", "ns/data", 2)
	before := f.mappings(t)
	shortLockTimeout(t)
	holdMappingLock(t, f.a)

	id := f.a.hashProjectName("pv_pvc_2222")
	err := f.a.retireStaleMapping(context.Background(), f.pv(t, "pvc-2222"), filepath.Join(f.a.nfsBasePath, "ns/data"), "pv_pvc_2222", id, 2*oneGi, false, nil)
	if !errors.Is(err, quota.ErrMappingFilesLocked) || f.mappings(t) != before {
		t.Errorf("err = %v\n%s", err, f.mappings(t))
	}
}

// Recovery that could not run for lack of file descriptors has not happened
// either, so the start fails as for a held lock.
func TestRun_FailsWhenRecoveryRunsOutOfFiles(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	a := f.a
	files := map[string]string{a.projectsFile: "", a.projidFile: "pv_a:12\n", filepath.Join(a.stateDir, "projects.pending"): "12:/d/a\n"}
	writeFiles(t, files)
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	restore := func() { _ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit) }
	t.Cleanup(restore)
	none := limit
	none.Cur = 0
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &none); err != nil {
		t.Fatal(err)
	}

	// Ends the sync loop of an agent that wrongly starts.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	err := a.Run(ctx)
	restore()
	if !errors.Is(err, syscall.EMFILE) {
		t.Fatalf("Run = %v, want EMFILE", err)
	}
	wantFiles(t, files)
}

// btrfs keeps no mapping files, so their lock is none of its business.
func TestBtrfsOrphanRemovalLeavesTheMappingFilesAlone(t *testing.T) {
	shortLockTimeout(t)
	a := orphanAgent(t, "gone")
	a.fsType = quota.FSTypeBtrfs
	entries := withAudit(t, a)
	dir := filepath.Join(a.nfsBasePath, "gone")
	files := map[string]string{a.projectsFile: "12:" + dir + "\n", a.projidFile: "pv_a:12\n"}
	writeFiles(t, files)
	holdMappingLock(t, a)

	if err := a.removeQuotaForPath(dir); err != nil {
		t.Errorf("removeQuotaForPath = %v", err)
	}
	if err := a.RemoveOrphan(ui.OrphanInfo{Path: dir, DirName: "gone"}); err != nil {
		t.Fatal(err)
	}
	wantFiles(t, files)
	if got := entries(audit.ActionDelete); len(got) != 0 {
		t.Errorf("DELETE entries = %+v", got)
	}
}

// An unreadable mapping file is not "no project": the directory still goes,
// the failure is recorded and neither file is half removed from.
func TestRemoveOrphan_UnreadableMappingFileIsAudited(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	for _, unreadable := range []string{"projects", "projid"} {
		t.Run(unreadable, func(t *testing.T) {
			a := orphanAgent(t, "gone")
			entries := withAudit(t, a)
			dir := filepath.Join(a.nfsBasePath, "gone")
			files := map[string]string{a.projectsFile: "12:" + dir + "\n", a.projidFile: "pv_a:12\n"}
			writeFiles(t, files)
			path := map[string]string{"projects": a.projectsFile, "projid": a.projidFile}[unreadable]
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(path, 0644) })

			if err := a.RemoveOrphan(ui.OrphanInfo{Path: dir, DirName: "gone"}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(dir); !os.IsNotExist(err) {
				t.Errorf("directory: %v", err)
			}
			if err := os.Chmod(path, 0644); err != nil {
				t.Fatal(err)
			}
			wantFiles(t, files)
			got := entries(audit.ActionDelete)
			if len(got) != 1 || got[0].Success || got[0].Path != dir || got[0].Error == "" {
				t.Errorf("DELETE entries = %+v", got)
			}
		})
	}
}
