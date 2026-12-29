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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/history"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

func TestSettersAndGetters(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())

	a.SetProcessAllNFS(true)
	a.SetQuotaPath("/quota")
	a.SetSyncInterval(5 * time.Second)
	logger, err := audit.NewLogger(audit.Config{Enabled: false})
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	a.SetAuditLogger(logger)
	a.SetEnableAutoCleanup(true)
	a.SetCleanupIntervalDuration(2 * time.Minute)
	a.SetOrphanGracePeriodDuration(3 * time.Hour)
	a.SetCleanupDryRunFlag(false)
	a.SetEnablePolicy(true)

	if !a.processAllNFS || a.quotaPath != "/quota" || a.syncInterval != 5*time.Second {
		t.Fatalf("basic setters did not apply: %+v", a)
	}
	if a.EnableAutoCleanup() != true || a.CleanupDryRun() != false {
		t.Fatalf("cleanup getters mismatch")
	}
	if a.OrphanGracePeriod() != 3*time.Hour || a.CleanupInterval() != 2*time.Minute {
		t.Fatalf("duration getters mismatch")
	}
	if !a.EnablePolicy() || a.AuditLogger() != logger {
		t.Fatalf("policy/audit getters mismatch")
	}
	if a.BasePath() == "" {
		t.Fatalf("BasePath should return nfsBasePath")
	}
	if got := a.AppliedQuotaCount(); got != 0 {
		t.Fatalf("AppliedQuotaCount = %d, want 0", got)
	}
}

func TestShouldProcessPV(t *testing.T) {
	tests := []struct {
		name string
		pv   *v1.PersistentVolume
		mod  func(a *QuotaAgent)
		want bool
	}{
		{
			name: "not bound",
			pv:   &v1.PersistentVolume{Status: v1.PersistentVolumeStatus{Phase: v1.VolumePending}},
			want: false,
		},
		{
			name: "no NFS or CSI source",
			pv:   &v1.PersistentVolume{Status: v1.PersistentVolumeStatus{Phase: v1.VolumeBound}},
			want: false,
		},
		{
			name: "processAllNFS true takes native NFS regardless of annotation",
			pv: &v1.PersistentVolume{
				Status: v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
				Spec:   v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{NFS: &v1.NFSVolumeSource{}}},
			},
			mod:  func(a *QuotaAgent) { a.processAllNFS = true },
			want: true,
		},
		{
			name: "CSI matching driver always processed",
			pv: &v1.PersistentVolume{
				Status: v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
				Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{
					CSI: &v1.CSIPersistentVolumeSource{Driver: "example.com/nfs"},
				}},
			},
			want: true,
		},
		{
			name: "CSI non-matching driver and no NFS",
			pv: &v1.PersistentVolume{
				Status: v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
				Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{
					CSI: &v1.CSIPersistentVolumeSource{Driver: "other/driver"},
				}},
			},
			want: false,
		},
		{
			name: "native NFS without annotations",
			pv: &v1.PersistentVolume{
				Status: v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
				Spec:   v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{NFS: &v1.NFSVolumeSource{}}},
			},
			want: false,
		},
		{
			name: "native NFS with matching provisioner annotation",
			pv: &v1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"pv.kubernetes.io/provisioned-by": "example.com/nfs"}},
				Status:     v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
				Spec:       v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{NFS: &v1.NFSVolumeSource{}}},
			},
			want: true,
		},
		{
			name: "native NFS with mismatched provisioner annotation",
			pv: &v1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"pv.kubernetes.io/provisioned-by": "other/provisioner"}},
				Status:     v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
				Spec:       v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{NFS: &v1.NFSVolumeSource{}}},
			},
			want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAgent(t, fake.NewSimpleClientset())
			a.provisionerName = "example.com/nfs"
			if tc.mod != nil {
				tc.mod(a)
			}
			if got := a.shouldProcessPV(tc.pv); got != tc.want {
				t.Errorf("shouldProcessPV() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestGetNFSPath(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())

	tests := []struct {
		name string
		pv   *v1.PersistentVolume
		want string
	}{
		{
			name: "native NFS",
			pv:   &v1.PersistentVolume{Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{NFS: &v1.NFSVolumeSource{Path: "/exports/pvc-1"}}}},
			want: "/exports/pvc-1",
		},
		{
			name: "CSI share+subDir",
			pv: &v1.PersistentVolume{Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{CSI: &v1.CSIPersistentVolumeSource{
				VolumeAttributes: map[string]string{"share": "/exports", "subDir": "pvc-2"},
			}}}},
			want: "/exports/pvc-2",
		},
		{
			name: "CSI share+subdir lowercase fallback",
			pv: &v1.PersistentVolume{Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{CSI: &v1.CSIPersistentVolumeSource{
				VolumeAttributes: map[string]string{"share": "/exports", "subdir": "pvc-3"},
			}}}},
			want: "/exports/pvc-3",
		},
		{
			name: "CSI share only falls back to PV name",
			pv: &v1.PersistentVolume{
				ObjectMeta: metav1.ObjectMeta{Name: "pvc-4"},
				Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{CSI: &v1.CSIPersistentVolumeSource{
					VolumeAttributes: map[string]string{"share": "/exports"},
				}}},
			},
			want: "/exports/pvc-4",
		},
		{
			name: "CSI missing attributes",
			pv:   &v1.PersistentVolume{Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{CSI: &v1.CSIPersistentVolumeSource{}}}},
			want: "",
		},
		{
			name: "no source",
			pv:   &v1.PersistentVolume{},
			want: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := a.getNFSPath(tc.pv); got != tc.want {
				t.Errorf("getNFSPath() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestNfsPathToLocal(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.nfsServerPath = "/exports"

	if got := a.nfsPathToLocal("/exports/pvc-1"); got != filepath.Join(a.nfsBasePath, "pvc-1") {
		t.Errorf("prefixed path = %q", got)
	}
	// No matching prefix falls back to basename join.
	if got := a.nfsPathToLocal("/other/deep/pvc-2"); got != filepath.Join(a.nfsBasePath, "pvc-2") {
		t.Errorf("fallback path = %q", got)
	}
}

func TestGetProjectName(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())

	withAnnotation := &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pvc-1", Annotations: map[string]string{AnnotationProjectName: "custom-name"}},
	}
	if got := a.getProjectName(withAnnotation); got != "custom-name" {
		t.Errorf("getProjectName() = %q, want custom-name", got)
	}

	longName := &v1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: strings.Repeat("a-", 40)}}
	got := a.getProjectName(longName)
	if !strings.HasPrefix(got, "pv_") || len(got) != len("pv_")+32 {
		t.Errorf("getProjectName() truncation = %q (len %d)", got, len(got))
	}

	derived := &v1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "my-pv"}}
	if got := a.getProjectName(derived); got != "pv_my_pv" {
		t.Errorf("getProjectName() = %q, want pv_my_pv", got)
	}
}

func TestHashProjectNameDeterministic(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	h1 := a.hashProjectName("same-name")
	h2 := a.hashProjectName("same-name")
	if h1 != h2 || h1 == 0 {
		t.Fatalf("hashProjectName not deterministic/non-zero: %d vs %d", h1, h2)
	}
	if a.hashProjectName("different-name") == h1 {
		t.Fatalf("different names unexpectedly hashed the same")
	}
}

func TestGenerateProjectIDCollision(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.knownProjectIDs = make(map[uint32]string)

	id := a.hashProjectName("proj-a")
	// Force a collision: id already claimed by a different project name.
	a.knownProjectIDs[id] = "someone-else"

	got, err := a.generateProjectID("proj-a")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got == id {
		t.Fatalf("expected generateProjectID to skip the colliding id")
	}
	if a.knownProjectIDs[got] != "proj-a" {
		t.Fatalf("cache not updated for resolved id")
	}

	// Same name again should now return the same cached id without collision handling.
	got2, err := a.generateProjectID("proj-a")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got2 != got {
		t.Fatalf("generateProjectID not stable for same project name: %d vs %d", got2, got)
	}
}

func TestGenerateProjectIDExhaustion(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.knownProjectIDs = make(map[uint32]string)

	// Fill every ID generateProjectID would probe (the hash-derived start
	// plus up to maxProjectIDProbe consecutive IDs) with a different name,
	// so no free slot exists within the bound. This must return an error
	// promptly rather than loop forever, which is exactly the regression
	// this test guards against.
	id := a.hashProjectName("proj-exhausted")
	for i := 0; i <= maxProjectIDProbe; i++ {
		a.knownProjectIDs[id] = fmt.Sprintf("someone-else-%d", i)
		id++
		if id == 0 {
			id = 1
		}
	}

	if _, err := a.generateProjectID("proj-exhausted"); err == nil {
		t.Fatal("expected an error when the probe bound is exhausted")
	} else if !errors.Is(err, errProjectIDExhausted) {
		t.Fatalf("expected errProjectIDExhausted, got: %v", err)
	}
}

func TestLoadExistingProjectIDs(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())

	content := "# comment\n\nproj_one:5\nproj_two:7\nmalformed-line\n"
	if err := os.WriteFile(a.projidFile, []byte(content), 0644); err != nil {
		t.Fatalf("write projid: %v", err)
	}

	ids := a.loadExistingProjectIDs()
	if ids[5] != "proj_one" || ids[7] != "proj_two" {
		t.Fatalf("unexpected ids map: %+v", ids)
	}
	if len(ids) != 2 {
		t.Fatalf("expected 2 entries, got %d: %+v", len(ids), ids)
	}

	// Missing file should return an empty map, not an error.
	missing := newTestAgent(t, fake.NewSimpleClientset())
	missing.projidFile = filepath.Join(t.TempDir(), "does-not-exist")
	if ids := missing.loadExistingProjectIDs(); len(ids) != 0 {
		t.Fatalf("expected empty map for missing file, got %+v", ids)
	}
}

// TestMarkOrphanedProjectIDsAsTaken verifies an ID present in projects but
// absent from projid (the exact half-applied shape CheckProjectFileConsistency
// reports) gets folded into the knownProjectIDs cache as taken, while an
// already-known entry is left untouched.
func TestMarkOrphanedProjectIDsAsTaken(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	content := "10:/export/orphan\n20:/export/known\n"
	if err := os.WriteFile(a.projectsFile, []byte(content), 0644); err != nil {
		t.Fatalf("write projects: %v", err)
	}

	ids := map[uint32]string{20: "pv_known"}
	a.markOrphanedProjectIDsAsTaken(ids)

	if _, ok := ids[10]; !ok {
		t.Fatalf("expected orphaned id 10 to be marked as taken, got %+v", ids)
	}
	if ids[20] != "pv_known" {
		t.Fatalf("expected known entry to be left untouched, got %q", ids[20])
	}
}

// TestGenerateProjectID_ConvergesPastOrphanedProjectsFileID is the
// regression test for the allocator/validator disagreement a code review of
// this change surfaced: without markOrphanedProjectIDsAsTaken folding
// projects-file orphans into the cache, generateProjectID (which only reads
// projid) would consider an orphaned ID free, deterministically re-hash the
// same project onto it every sync cycle, and have AddProject's identity
// validation reject it every single time — a permanent, self-inflicted
// failure loop instead of the probe moving on to a genuinely free ID.
func TestGenerateProjectID_ConvergesPastOrphanedProjectsFileID(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	projectName := "pv_orphan_target"
	orphanID := a.hashProjectName(projectName)

	if err := os.WriteFile(a.projectsFile,
		[]byte(fmt.Sprintf("%d:/export/orphan\n", orphanID)), 0644); err != nil {
		t.Fatalf("write projects: %v", err)
	}
	// projidFile intentionally has no entry for orphanID: loadExistingProjectIDs
	// alone would consider it free.

	ids := a.loadExistingProjectIDs()
	a.markOrphanedProjectIDsAsTaken(ids)
	a.knownProjectIDs = ids

	got, err := a.generateProjectID(projectName)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got == orphanID {
		t.Fatalf("expected the probe to skip the orphaned id %d, got the same id back", orphanID)
	}

	// The resulting ID must actually be usable: AddProject must accept it
	// cleanly against the same files, proving real convergence rather than
	// landing on a second conflicting ID.
	if err := quota.AddProject("/export/new", projectName, got, a.projectsFile, a.projidFile, t.TempDir()); err != nil {
		t.Fatalf("expected the converged id to be usable, got: %v", err)
	}
}

func TestLoadProjects(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	content := "1:/data/pvc-1\n2:/data/pvc-2\n"
	if err := os.WriteFile(a.projectsFile, []byte(content), 0644); err != nil {
		t.Fatalf("write projects: %v", err)
	}

	if err := a.loadProjects(); err != nil {
		t.Fatalf("loadProjects: %v", err)
	}
	if _, ok := a.appliedQuotas["/data/pvc-1"]; !ok {
		t.Fatalf("expected /data/pvc-1 to be tracked")
	}
	if _, ok := a.appliedQuotas["/data/pvc-2"]; !ok {
		t.Fatalf("expected /data/pvc-2 to be tracked")
	}

	// Existing entries should not be clobbered.
	a.appliedQuotas["/data/pvc-1"] = appliedQuota{enforcedBytes: 999}
	if err := a.loadProjects(); err != nil {
		t.Fatalf("loadProjects (second call): %v", err)
	}
	if a.appliedQuotas["/data/pvc-1"].enforcedBytes != 999 {
		t.Fatalf("loadProjects overwrote an already-known path")
	}

	// Error path: projectsFile pointing at a directory causes a real read error.
	dirAgent := newTestAgent(t, fake.NewSimpleClientset())
	dirAgent.projectsFile = t.TempDir()
	if err := dirAgent.loadProjects(); err == nil {
		t.Fatalf("expected error when projectsFile is a directory")
	}
}

// TestLoadProjects_ReportsInconsistentFiles verifies loadProjects surfaces
// (via slog.Error) a half-applied projects/projid pair — the on-disk shape
// the reported defect could leave behind — without failing the call or
// attempting to auto-repair it.
func TestLoadProjects_ReportsInconsistentFiles(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	// id 3 is fully consistent; id 5 has a path in projects but no name in
	// projid — the exact half-applied shape the reported defect produced.
	if err := os.WriteFile(a.projectsFile, []byte("3:/export/pvc-a\n5:/export/pvc-a-new\n"), 0644); err != nil {
		t.Fatalf("write projects: %v", err)
	}
	if err := os.WriteFile(a.projidFile, []byte("pvc_a:3\n"), 0644); err != nil {
		t.Fatalf("write projid: %v", err)
	}

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	if err := a.loadProjects(); err != nil {
		t.Fatalf("loadProjects should report, not fail, on inconsistent files: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "Inconsistent project identity files detected") {
		t.Errorf("expected a reported mismatch in the logs, got: %s", out)
	}
	if !strings.Contains(out, "level=ERROR") {
		t.Errorf("expected the mismatch to be logged at Error level, got: %s", out)
	}
}

func TestDetectFilesystemType(t *testing.T) {
	tests := []struct {
		name      string
		findmnt   string
		wantErr   bool
		wantFSVal string
	}{
		{name: "xfs supported", findmnt: "xfs\n", wantFSVal: quota.FSTypeXFS},
		{name: "ext4 supported", findmnt: "ext4\n", wantFSVal: quota.FSTypeExt4},
		{name: "btrfs supported", findmnt: "btrfs\n", wantFSVal: quota.FSTypeBtrfs},
		{name: "unsupported type", findmnt: "ntfs\n", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
				if name == "findmnt" {
					return []byte(tc.findmnt), nil
				}
				return nil, nil
			}}
			withFakeRunner(t, r)

			a := newTestAgent(t, fake.NewSimpleClientset())
			err := a.detectFilesystemType()
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("detectFilesystemType: %v", err)
			}
			if a.fsType != tc.wantFSVal {
				t.Fatalf("fsType = %q, want %q", a.fsType, tc.wantFSVal)
			}
		})
	}
}

func TestCheckQuotaAvailable(t *testing.T) {
	t.Run("xfs success", func(t *testing.T) {
		withFakeRunner(t, xfsHappyRunner())
		a := newTestAgent(t, fake.NewSimpleClientset())
		a.fsType = quota.FSTypeXFS
		if err := a.checkQuotaAvailable(); err != nil {
			t.Fatalf("checkQuotaAvailable: %v", err)
		}
	})

	t.Run("ext4 success", func(t *testing.T) {
		withFakeRunner(t, &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			return []byte(""), nil
		}})
		a := newTestAgent(t, fake.NewSimpleClientset())
		a.fsType = quota.FSTypeExt4
		if err := a.checkQuotaAvailable(); err != nil {
			t.Fatalf("checkQuotaAvailable: %v", err)
		}
	})

	t.Run("btrfs success", func(t *testing.T) {
		withFakeRunner(t, &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			if name == "btrfs" && len(args) > 0 && args[0] == "--version" {
				return []byte("btrfs-progs v6.1"), nil
			}
			if name == "btrfs" && len(args) > 0 && args[0] == "qgroup" && args[1] == "show" {
				return []byte("qgroupid rfer excl max_rfer max_excl path\n"), nil
			}
			return nil, errors.New("unexpected command")
		}})
		a := newTestAgent(t, fake.NewSimpleClientset())
		a.fsType = quota.FSTypeBtrfs
		if err := a.checkQuotaAvailable(); err != nil {
			t.Fatalf("checkQuotaAvailable: %v", err)
		}
	})

	t.Run("unsupported fsType", func(t *testing.T) {
		a := newTestAgent(t, fake.NewSimpleClientset())
		a.fsType = "ntfs"
		if err := a.checkQuotaAvailable(); err == nil {
			t.Fatalf("expected error for unsupported fsType")
		}
	})
}

// ensureQuotaFixture wires an agent + PV + fake client ready for ensureQuota tests.
func ensureQuotaFixture(t *testing.T, capacityGi int64) (*QuotaAgent, *v1.PersistentVolume, *fake.Clientset) {
	t.Helper()
	pv := newBoundPV("pv-1", "/exports/pvc-1", capacityGi)
	client := fake.NewSimpleClientset(pv)
	a := newTestAgent(t, client)
	a.nfsServerPath = "/exports"
	localPath := a.nfsPathToLocal("/exports/pvc-1")
	if err := os.MkdirAll(localPath, 0755); err != nil {
		t.Fatalf("mkdir localPath: %v", err)
	}
	return a, pv, client
}

func TestEnsureQuotaSuccess(t *testing.T) {
	withFakeRunner(t, xfsHappyRunner())
	a, pv, client := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS

	ctx := context.Background()
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("ensureQuota: %v", err)
	}

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	if a.appliedQuotas[localPath].enforcedBytes == 0 {
		t.Fatalf("expected appliedQuotas to be recorded")
	}

	updated, err := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusApplied {
		t.Fatalf("expected quota status applied, got %q", updated.Annotations[AnnotationQuotaStatus])
	}

	// Re-running with the same capacity should be a no-op (skip branch).
	callsBefore := 0
	// nothing else to assert directly on calls without exposing the runner; verifying idempotence via error/state is enough.
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("second ensureQuota: %v", err)
	}
	_ = callsBefore
}

func TestEnsureQuota_XFS_VerifyUsesSingleProjectReadBack(t *testing.T) {
	runner, _ := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)

	a, pv, _ := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS

	ctx := context.Background()
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("ensureQuota: %v", err)
	}

	// Verify that runner calls included the single-project read-back (-n -L <id> -U <id>)
	// and never called the full filesystem report without -L/-U.
	calls := runner.callsSnapshot()
	var calledSingleProjectReport bool
	var calledFullReport bool
	var reportCmds []string

	for _, c := range calls {
		if c.name == "xfs_quota" && len(c.args) >= 3 && c.args[1] == "-c" && strings.HasPrefix(c.args[2], "report") {
			reportCmds = append(reportCmds, c.args[2])
			if strings.Contains(c.args[2], "-L") && strings.Contains(c.args[2], "-U") && strings.Contains(c.args[2], "-n") {
				calledSingleProjectReport = true
			} else {
				calledFullReport = true
			}
		}
	}

	if !calledSingleProjectReport {
		t.Fatalf("expected single-project read-back report call with -n -L -U, got calls: %v", reportCmds)
	}
	if calledFullReport {
		t.Fatalf("expected no full filesystem report calls without -L/-U during XFS verify, got: %v", reportCmds)
	}

	// Verify that verifyQuotaOnDisk does not read projectsFile or projidFile.
	// Point both files to nonexistent paths; if verifyQuotaOnDisk tried to read them,
	// it would fail. With the single-project read-back, it succeeds.
	a.SetProjectsFile("/does/not/exist/projects")
	a.SetProjidFile("/does/not/exist/projid")

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	projectName := a.getProjectName(pv)
	projectID, err := a.generateProjectID(projectName)
	if err != nil {
		t.Fatalf("generateProjectID: %v", err)
	}

	// verifyQuotaOnDisk directly with nonexistent mapping files
	if _, err := a.verifyQuotaOnDisk(localPath, projectID, 1024*1024*1024, 1024*1024*1024); err != nil {
		t.Fatalf("verifyQuotaOnDisk should not depend on projects/projid files, but failed with: %v", err)
	}
}

func TestEnsureQuotaBtrfsSuccess(t *testing.T) {
	// The runner tracks the `qgroup limit` call's (path -> byte limit) and
	// answers a later `qgroup show` from that state, so ensureQuota's
	// post-apply read-back verification (verifyQuotaOnDisk, #10) sees the
	// limit it just applied instead of an unhandled-command error.
	var mu sync.Mutex
	limits := map[string]string{} // path -> byte limit string
	withFakeRunner(t, &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		if name == "btrfs" && args[0] == "subvolume" && args[1] == "show" {
			return []byte("Name: my-subvolume\nUUID: 1234"), nil
		}
		if name == "btrfs" && args[0] == "qgroup" && args[1] == "limit" {
			mu.Lock()
			limits[args[3]] = args[2]
			mu.Unlock()
			return []byte(""), nil
		}
		if name == "btrfs" && args[0] == "qgroup" && args[1] == "show" {
			mu.Lock()
			defer mu.Unlock()
			var sb strings.Builder
			sb.WriteString("qgroupid rfer excl max_rfer max_excl path\n-------- ---- ---- -------- -------- ----\n")
			for path, bytes := range limits {
				fmt.Fprintf(&sb, "0/256 %s %s %s none %s\n", bytes, bytes, bytes, path)
			}
			return []byte(sb.String()), nil
		}
		return nil, errors.New("unexpected command")
	}})
	a, pv, client := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeBtrfs

	ctx := context.Background()
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("ensureQuota: %v", err)
	}

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	if a.appliedQuotas[localPath].enforcedBytes == 0 {
		t.Fatalf("expected appliedQuotas to be recorded")
	}

	updated, err := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusApplied {
		t.Fatalf("expected quota status applied, got %q", updated.Annotations[AnnotationQuotaStatus])
	}
}

func TestEnsureQuotaNoCapacity(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	pv := &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-nocap"},
		Spec:       v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{NFS: &v1.NFSVolumeSource{Path: "/exports/x"}}},
	}
	if err := a.ensureQuota(context.Background(), pv, 0); err == nil || !strings.Contains(err.Error(), "no storage capacity") {
		t.Fatalf("expected no-capacity error, got %v", err)
	}
}

func TestEnsureQuotaNoNFSPath(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	pv := newBoundPV("pv-nopath", "", 1)
	pv.Spec.NFS = nil // remove NFS source, leaving no way to compute a path
	if err := a.ensureQuota(context.Background(), pv, 0); err == nil || !strings.Contains(err.Error(), "no NFS path") {
		t.Fatalf("expected no-NFS-path error, got %v", err)
	}
}

func TestEnsureQuotaDirectoryMissing(t *testing.T) {
	pv := newBoundPV("pv-missing-dir", "/exports/pvc-missing", 1)
	client := fake.NewSimpleClientset(pv)
	a := newTestAgent(t, client)
	a.nfsServerPath = "/exports"
	// Note: local directory intentionally not created.

	if err := a.ensureQuota(context.Background(), pv, 0); err != nil {
		t.Fatalf("expected nil error (skip) when directory missing, got %v", err)
	}
	localPath := a.nfsPathToLocal("/exports/pvc-missing")
	if _, ok := a.appliedQuotas[localPath]; ok {
		t.Fatalf("appliedQuotas should not be set when directory is missing")
	}
}

func TestEnsureQuotaUnsupportedFilesystem(t *testing.T) {
	a, pv, client := ensureQuotaFixture(t, 1)
	// a.fsType left at zero value ("") -> applyQuota hits the default/unsupported branch.

	ctx := context.Background()
	if err := a.ensureQuota(ctx, pv, 0); err == nil || !strings.Contains(err.Error(), "unsupported filesystem type") {
		t.Fatalf("expected unsupported filesystem error, got %v", err)
	}

	updated, err := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusFailed {
		t.Fatalf("expected quota status failed, got %q", updated.Annotations[AnnotationQuotaStatus])
	}
}

func TestEnsureQuotaCommandFailure(t *testing.T) {
	r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		if name == "xfs_quota" && len(args) >= 3 && strings.Contains(args[2], "project -s -p") {
			return []byte("boom"), errors.New("xfs_quota project init failed")
		}
		return xfsHappyRunner().fn(name, args...)
	}}
	withFakeRunner(t, r)

	a, pv, client := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS

	ctx := context.Background()
	if err := a.ensureQuota(ctx, pv, 0); err == nil {
		t.Fatalf("expected command failure error")
	}

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	if _, ok := a.appliedQuotas[localPath]; ok {
		t.Fatalf("appliedQuotas should not be set on failure")
	}

	updated, err := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusFailed {
		t.Fatalf("expected quota status failed, got %q", updated.Annotations[AnnotationQuotaStatus])
	}
}

// TestEnsureQuota_VerificationFailureNotReportedApplied covers #10's core
// case: the apply command itself exits 0 (project init + limit both
// "succeed"), but the read-back report doesn't show the project at all --
// simulating the kernel not actually holding the state the tool claimed to
// set. This must be treated the same as an apply command failure: no
// caching, no QuotaStatusApplied, a distinct verification-failure count.
func TestEnsureQuota_VerificationFailureNotReportedApplied(t *testing.T) {
	r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		if name == "xfs_quota" && len(args) >= 3 && strings.HasPrefix(args[2], "report") {
			// The kernel's report doesn't show the project the preceding
			// `limit -p` call just "applied" -- as if the mutation never
			// actually took effect despite the command exiting 0.
			return []byte("Project ID   Used   Soft   Hard   Warn/Grace\n"), nil
		}
		return xfsHappyRunner().fn(name, args...)
	}}
	withFakeRunner(t, r)

	a, pv, client := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS

	ctx := context.Background()
	err := a.ensureQuota(ctx, pv, 0)
	if err == nil {
		t.Fatalf("expected verification-failure error")
	}
	if !strings.Contains(err.Error(), "read-back verification failed") {
		t.Fatalf("expected error to mention read-back verification, got: %v", err)
	}
	if !errors.Is(err, errQuotaVerificationFailed) {
		t.Fatalf("expected errors.Is(err, errQuotaVerificationFailed) to hold, for reconcile_queue.go's retry-reason classification; got: %v", err)
	}

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	if _, ok := a.appliedQuotas[localPath]; ok {
		t.Fatalf("appliedQuotas should not be set when read-back verification fails")
	}

	updated, err := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusFailed {
		t.Fatalf("expected quota status failed, got %q", updated.Annotations[AnnotationQuotaStatus])
	}
	if updated.Annotations[AnnotationEnforcedLimitBytes] != "" {
		t.Fatalf("enforced-limit-bytes should not be set for a verification failure, got %q", updated.Annotations[AnnotationEnforcedLimitBytes])
	}

	if got := a.VerificationFailures(); got != 1 {
		t.Fatalf("VerificationFailures() = %d, want 1", got)
	}
}

// TestEnsureQuota_VerificationMismatchedValueNotReportedApplied covers the
// value-comparison branch specifically (as opposed to the "path missing
// entirely" branch the test above covers) -- the report finds the project
// at the right path, but with a different hard limit than what was
// actually requested, simulating on-disk drift from the desired state.
// Deleting the value comparison in verifyQuotaOnDisk entirely (leaving only
// the "found" check) would make every other test in this file still pass,
// since xfsHappyRunner's fake always reports back whatever value the
// preceding `limit -p` call sent it -- this test is the one that would
// catch that regression.
func TestEnsureQuota_VerificationMismatchedValueNotReportedApplied(t *testing.T) {
	r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		if name == "xfs_quota" && len(args) >= 3 && strings.HasPrefix(args[2], "report") {
			// Drift: the on-disk hard limit doesn't match what the
			// preceding limit -p call for this project ID actually set.
			id := "pv_pv_1"
			fields := strings.Fields(args[2])
			for i := 0; i < len(fields)-1; i++ {
				if fields[i] == "-L" {
					id = fields[i+1]
					break
				}
			}
			return []byte(fmt.Sprintf("Project ID   Used   Soft   Hard   Warn/Grace\n#%s     0      0      1    00 [------]\n", id)), nil
		}
		return xfsHappyRunner().fn(name, args...)
	}}
	withFakeRunner(t, r)

	a, pv, client := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS

	ctx := context.Background()
	err := a.ensureQuota(ctx, pv, 0)
	if err == nil {
		t.Fatalf("expected verification-failure error for a mismatched on-disk value")
	}
	if !strings.Contains(err.Error(), "does not match expected enforced value") {
		t.Fatalf("expected error to mention the value mismatch, got: %v", err)
	}

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	if _, ok := a.appliedQuotas[localPath]; ok {
		t.Fatalf("appliedQuotas should not be set when the on-disk value doesn't match")
	}

	updated, err := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusFailed {
		t.Fatalf("expected quota status failed, got %q", updated.Annotations[AnnotationQuotaStatus])
	}
}

// TestEnsureQuota_NonGiCapacitySucceeds is the direct regression test for
// the bug an independent review found in this same change: XFS/ext4 floor
// the requested size to whole KB before enforcing it (ApplyXFSQuota's
// bhard=%dk), so comparing read-back state against the raw requested byte
// count -- instead of quota.ExpectedEnforcedBytes' floored value -- made
// verifyQuotaOnDisk reject every correctly-applied PV whose capacity isn't
// already a 1024-byte multiple. Every other ensureQuota test in this file
// uses a Gi-multiple capacity via newBoundPV/ensureQuotaFixture, which is
// exactly why this slipped through: 1Gi is already 1024-byte-aligned, so
// the floor is a no-op and the bug is invisible.
func TestEnsureQuota_NonGiCapacitySucceeds(t *testing.T) {
	withFakeRunner(t, xfsHappyRunner())

	pv := &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-nongi"},
		Spec: v1.PersistentVolumeSpec{
			// 1G decimal SI = 1,000,000,000 bytes -- not a multiple of 1024.
			Capacity: v1.ResourceList{v1.ResourceStorage: *resource.NewQuantity(1000000000, resource.DecimalSI)},
			PersistentVolumeSource: v1.PersistentVolumeSource{
				NFS: &v1.NFSVolumeSource{Server: "nfs.example.com", Path: "/exports/pvc-nongi"},
			},
			ClaimRef: &v1.ObjectReference{Namespace: "default", Name: "pv-nongi-claim"},
		},
		Status: v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
	}
	client := fake.NewSimpleClientset(pv)
	a := newTestAgent(t, client)
	a.nfsServerPath = "/exports"
	a.fsType = quota.FSTypeXFS
	localPath := a.nfsPathToLocal("/exports/pvc-nongi")
	if err := os.MkdirAll(localPath, 0755); err != nil {
		t.Fatalf("mkdir localPath: %v", err)
	}

	ctx := context.Background()
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("ensureQuota: %v", err)
	}

	if _, ok := a.appliedQuotas[localPath]; !ok {
		t.Fatalf("expected appliedQuotas to be recorded for a non-Gi-multiple capacity")
	}

	updated, err := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusApplied {
		t.Fatalf("expected quota status applied, got %q", updated.Annotations[AnnotationQuotaStatus])
	}
}

// TestEnsureQuota_ProjectIdentityConflictFailsPVWithoutCrashing verifies
// the AddProject identity-conflict path (project.go's checkProjectIdentityConflict)
// surfaces through ensureQuota as a plain error — setting the PV to
// QuotaStatusFailed and leaving the on-disk projid entry untouched — rather
// than panicking or silently applying a quota under a stale ID.
func TestEnsureQuota_ProjectIdentityConflictFailsPVWithoutCrashing(t *testing.T) {
	withFakeRunner(t, xfsHappyRunner())
	a, pv, client := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS

	projectName := a.getProjectName(pv)
	conflictingID := a.hashProjectName(projectName) + 1 // deliberately not the ID generateProjectID will compute
	preexisting := fmt.Sprintf("%s:%d\n", projectName, conflictingID)
	if err := os.WriteFile(a.projidFile, []byte(preexisting), 0644); err != nil {
		t.Fatalf("seed projid file: %v", err)
	}

	ctx := context.Background()
	err := a.ensureQuota(ctx, pv, 0)
	if err == nil {
		t.Fatal("expected an error from a project identity conflict")
	}
	if !errors.Is(err, quota.ErrProjectConflict) {
		t.Fatalf("expected ErrProjectConflict, got: %v", err)
	}

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	if _, ok := a.appliedQuotas[localPath]; ok {
		t.Fatalf("appliedQuotas should not be set when identity validation fails")
	}

	updated, getErr := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("get pv: %v", getErr)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusFailed {
		t.Fatalf("expected quota status failed, got %q", updated.Annotations[AnnotationQuotaStatus])
	}

	data, readErr := os.ReadFile(a.projidFile)
	if readErr != nil {
		t.Fatalf("read projid file: %v", readErr)
	}
	if string(data) != preexisting {
		t.Fatalf("projid file must be left unmodified on conflict, got %q, want %q", string(data), preexisting)
	}
}

// TestEnsureQuota_ProjectNameWithColonFromAnnotationRejected proves the
// colon rejection is reachable from where the untrusted value actually
// enters: getProjectName returns the nfs.io/project-name annotation
// verbatim (unlike the derived-from-PV-name fallback, which only ever
// contains '-'/'_' and alphanumerics), so anyone who can create or patch a
// PV controls this string end to end into AddProject.
func TestEnsureQuota_ProjectNameWithColonFromAnnotationRejected(t *testing.T) {
	withFakeRunner(t, xfsHappyRunner())
	a, pv, client := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS
	if pv.Annotations == nil {
		pv.Annotations = map[string]string{}
	}
	pv.Annotations[AnnotationProjectName] = "evil:999"
	if _, err := client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update pv: %v", err)
	}

	ctx := context.Background()
	err := a.ensureQuota(ctx, pv, 0)
	if err == nil {
		t.Fatal("expected an error for a project name containing ':'")
	}

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	if _, ok := a.appliedQuotas[localPath]; ok {
		t.Fatalf("appliedQuotas should not be set when the name is rejected")
	}

	updated, getErr := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("get pv: %v", getErr)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusFailed {
		t.Fatalf("expected quota status failed, got %q", updated.Annotations[AnnotationQuotaStatus])
	}

	if data, readErr := os.ReadFile(a.projidFile); readErr == nil && len(data) != 0 {
		t.Errorf("projid file must not be written when the name is rejected, got %q", string(data))
	} else if readErr != nil && !os.IsNotExist(readErr) {
		t.Fatalf("unexpected error reading projid file: %v", readErr)
	}
}

func TestEnsureQuotaUpdateFlowWithAuditLogger(t *testing.T) {
	withFakeRunner(t, xfsHappyRunner())
	a, pv, _ := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS

	auditPath := filepath.Join(t.TempDir(), "audit.log")
	logger, err := audit.NewLogger(audit.Config{Enabled: true, FilePath: auditPath, NodeName: "n", AgentID: "a"})
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	a.SetAuditLogger(logger)

	ctx := context.Background()
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("initial ensureQuota: %v", err)
	}

	// Bump capacity to trigger the "isUpdate" branch (LogQuotaUpdate).
	pv.Spec.Capacity = v1.ResourceList{
		v1.ResourceStorage: *resource.NewQuantity(2*1024*1024*1024, resource.BinarySI),
	}

	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("update ensureQuota: %v", err)
	}

	data, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	if len(data) == 0 {
		t.Fatalf("expected audit log entries to be written")
	}
}

// TestEnsureQuota_ProjectIDExhaustionIsAudited guards #15's "allocation/
// release/reuse/collision 이벤트가 audit에 남는다" acceptance item for the
// exhaustion case: generateProjectID's error returns before ensureQuota
// ever reaches its LogQuotaCreate/LogQuotaUpdate call, so without a
// dedicated audit call on that path, an exhaustion failure left no audit
// trail at all -- silently invisible to anyone reviewing the audit log for
// why a PV never got its quota applied.
func TestEnsureQuota_ProjectIDExhaustionIsAudited(t *testing.T) {
	withFakeRunner(t, xfsHappyRunner())
	a, pv, _ := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS

	auditPath := filepath.Join(t.TempDir(), "audit.log")
	logger, err := audit.NewLogger(audit.Config{Enabled: true, FilePath: auditPath, NodeName: "n", AgentID: "a"})
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	a.SetAuditLogger(logger)

	// Exhaust every ID generateProjectID would probe for this PV's project
	// name (see TestGenerateProjectIDExhaustion for the same technique).
	projectName := a.getProjectName(pv)
	id := a.hashProjectName(projectName)
	a.knownProjectIDs = make(map[uint32]string)
	for i := 0; i <= maxProjectIDProbe; i++ {
		a.knownProjectIDs[id] = fmt.Sprintf("someone-else-%d", i)
		id++
		if id == 0 {
			id = 1
		}
	}

	ctx := context.Background()
	if err := a.ensureQuota(ctx, pv, 0); err == nil {
		t.Fatal("expected ensureQuota to fail when the project ID range is exhausted")
	}
	logger.Close()

	data, err := os.ReadFile(auditPath)
	if err != nil {
		t.Fatalf("read audit log: %v", err)
	}
	nl := bytes.IndexByte(data, '\n')
	if nl < 0 {
		t.Fatalf("expected an audit entry for the exhaustion failure, got no newline-terminated entry in: %q", data)
	}
	var entry audit.Entry
	if err := json.Unmarshal(data[:nl], &entry); err != nil {
		t.Fatalf("failed to parse audit entry: %v\nraw: %s", err, data)
	}
	if entry.Action != audit.ActionAllocate {
		t.Errorf("Action = %q, want %q", entry.Action, audit.ActionAllocate)
	}
	if entry.Success {
		t.Error("Success = true, want false")
	}
	if entry.ProjectName != projectName {
		t.Errorf("ProjectName = %q, want %q", entry.ProjectName, projectName)
	}
}

func TestSyncAllQuotas(t *testing.T) {
	withFakeRunner(t, xfsHappyRunner())

	matching := newBoundPV("pv-match", "/exports/pvc-match", 1)
	matching.Annotations = map[string]string{"pv.kubernetes.io/provisioned-by": "example.com/nfs"}
	nonBound := newBoundPV("pv-pending", "/exports/pvc-pending", 1)
	nonBound.Status.Phase = v1.VolumePending
	wrongProvisioner := newBoundPV("pv-other", "/exports/pvc-other", 1)
	wrongProvisioner.Annotations = map[string]string{"pv.kubernetes.io/provisioned-by": "someone/else"}

	client := fake.NewSimpleClientset(matching, nonBound, wrongProvisioner)
	a := newTestAgent(t, client)
	a.nfsServerPath = "/exports"
	a.fsType = quota.FSTypeXFS
	a.provisionerName = "example.com/nfs"

	for _, name := range []string{"pvc-match", "pvc-pending", "pvc-other"} {
		if err := os.MkdirAll(filepath.Join(a.nfsBasePath, name), 0755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}

	if err := a.syncAllQuotas(context.Background()); err != nil {
		t.Fatalf("syncAllQuotas: %v", err)
	}

	matchPath := a.nfsPathToLocal("/exports/pvc-match")
	if _, ok := a.appliedQuotas[matchPath]; !ok {
		t.Fatalf("expected matching PV to have quota applied")
	}
	pendingPath := a.nfsPathToLocal("/exports/pvc-pending")
	if _, ok := a.appliedQuotas[pendingPath]; ok {
		t.Fatalf("non-bound PV should have been skipped")
	}
	otherPath := a.nfsPathToLocal("/exports/pvc-other")
	if _, ok := a.appliedQuotas[otherPath]; ok {
		t.Fatalf("PV with mismatched provisioner annotation should have been skipped")
	}
}

func TestUpdateQuotaStatusMissingPV(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	pv := &v1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "does-not-exist"}}
	// Should log and return without panicking when the Get fails.
	if err := a.updateQuotaStatus(context.Background(), pv, QuotaStatusFailed, 0, "", "", ""); err == nil {
		t.Error("expected error when PV is missing, got nil")
	}
}

func TestUpdateQuotaStatusEnforcedLimitAnnotation(t *testing.T) {
	pv := &v1.PersistentVolume{ObjectMeta: metav1.ObjectMeta{Name: "pv-enforced-limit"}}
	clientset := fake.NewSimpleClientset(pv)
	a := newTestAgent(t, clientset)

	if err := a.updateQuotaStatus(context.Background(), pv, QuotaStatusApplied, 1073741824, "", "", ""); err != nil {
		t.Fatalf("updateQuotaStatus: %v", err)
	}

	got, err := clientset.CoreV1().PersistentVolumes().Get(context.Background(), pv.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Annotations[AnnotationEnforcedLimitBytes] != "1073741824" {
		t.Fatalf("enforced-limit-bytes annotation = %q, want %q", got.Annotations[AnnotationEnforcedLimitBytes], "1073741824")
	}

	// A subsequent failed attempt must not clobber the last known enforced
	// value -- it's still what the filesystem actually enforces.
	if err := a.updateQuotaStatus(context.Background(), pv, QuotaStatusFailed, 0, "", "", ""); err != nil {
		t.Fatalf("updateQuotaStatus: %v", err)
	}
	got, err = clientset.CoreV1().PersistentVolumes().Get(context.Background(), pv.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Annotations[AnnotationEnforcedLimitBytes] != "1073741824" {
		t.Fatalf("enforced-limit-bytes annotation after failed update = %q, want unchanged %q", got.Annotations[AnnotationEnforcedLimitBytes], "1073741824")
	}
	if got.Annotations[AnnotationQuotaStatus] != QuotaStatusFailed {
		t.Fatalf("quota-status annotation = %q, want %q", got.Annotations[AnnotationQuotaStatus], QuotaStatusFailed)
	}
}

func TestRecordHistoryNilStore(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.historyStore = nil
	a.recordHistory() // must be a no-op, not panic
}

func TestRecordHistoryWithStore(t *testing.T) {
	withFakeRunner(t, &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		if name == "df" {
			return []byte("Filesystem Type 1K-blocks Used Available Use% Mounted on\n/dev/sda1 ext4 100 10 90 10% /mnt\n"), nil
		}
		return []byte(""), nil
	}})

	a := newTestAgent(t, fake.NewSimpleClientset())
	if err := os.MkdirAll(filepath.Join(a.nfsBasePath, "pvc-hist"), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	store, err := history.NewStore(filepath.Join(t.TempDir(), "history.json"), time.Hour, 24*time.Hour)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	a.historyStore = store

	a.recordHistory() // exercises DetectFSType + GetDirUsages + Store.Record
}

func TestCollectHistoryStopsOnContextCancel(t *testing.T) {
	withFakeRunner(t, &fakeRunner{})
	a := newTestAgent(t, fake.NewSimpleClientset())
	store, err := history.NewStore(filepath.Join(t.TempDir(), "history.json"), time.Millisecond, time.Hour)
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	a.historyStore = store

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		a.collectHistory(ctx)
		close(done)
	}()

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("collectHistory did not stop after context cancellation")
	}
}

func TestLivenessOK_BeforeFirstHeartbeat(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.SetSyncInterval(time.Second)

	ok, reason := a.LivenessOK()
	if !ok {
		t.Fatalf("LivenessOK before any heartbeat should be ok, got reason %q", reason)
	}
}

func TestLivenessOK_FreshHeartbeat(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.SetSyncInterval(time.Minute)
	a.recordHeartbeat()

	ok, reason := a.LivenessOK()
	if !ok {
		t.Fatalf("LivenessOK with a fresh heartbeat should be ok, got reason %q", reason)
	}
}

func TestLivenessOK_StalledHeartbeat(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.SetSyncInterval(time.Millisecond)
	a.healthMu.Lock()
	a.lastHeartbeat = time.Now().Add(-time.Hour)
	a.healthMu.Unlock()

	ok, reason := a.LivenessOK()
	if ok {
		t.Fatalf("LivenessOK should not be ok when heartbeat is far older than the threshold")
	}
	if !strings.Contains(reason, "stalled") {
		t.Fatalf("reason = %q, want it to mention the stall", reason)
	}
}

func TestReadinessOK_ProgressesThroughStartup(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())

	if ok, reason := a.ReadinessOK(); ok || reason != "filesystem type not detected" {
		t.Fatalf("ReadinessOK before startup = (%v, %q), want (false, filesystem type not detected)", ok, reason)
	}

	a.setFilesystemDetected(true)
	if ok, reason := a.ReadinessOK(); ok || reason != "quota subsystem not available" {
		t.Fatalf("ReadinessOK after fs detection = (%v, %q), want (false, quota subsystem not available)", ok, reason)
	}

	a.setQuotaAvailable(true)
	if ok, reason := a.ReadinessOK(); ok || reason != "initial quota sync not yet completed" {
		t.Fatalf("ReadinessOK after quota available = (%v, %q), want (false, initial quota sync not yet completed)", ok, reason)
	}

	a.recordSyncResult(nil)
	if ok, reason := a.ReadinessOK(); !ok {
		t.Fatalf("ReadinessOK after a completed sync should be ready, got reason %q", reason)
	}
}

func TestReadinessOK_ZeroAppliedQuotasIsReady(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.setFilesystemDetected(true)
	a.setQuotaAvailable(true)
	a.recordSyncResult(nil)

	if got := a.AppliedQuotaCount(); got != 0 {
		t.Fatalf("expected zero applied quotas, got %d", got)
	}
	if ok, reason := a.ReadinessOK(); !ok {
		t.Fatalf("an agent with zero PVs to manage should be ready, got reason %q", reason)
	}
}

func TestReadinessOK_FlipsBackAfterRepeatedSyncFailures(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.setFilesystemDetected(true)
	a.setQuotaAvailable(true)
	a.recordSyncResult(nil)

	for i := 0; i < readinessSyncFailureThreshold; i++ {
		a.recordSyncResult(errors.New("list PVs failed"))
	}

	ok, reason := a.ReadinessOK()
	if ok {
		t.Fatalf("ReadinessOK should flip to not-ready after %d consecutive sync failures", readinessSyncFailureThreshold)
	}
	if !strings.Contains(reason, "consecutive failures") {
		t.Fatalf("reason = %q, want it to mention consecutive failures", reason)
	}

	// A subsequent success resets the streak.
	a.recordSyncResult(nil)
	if ok, reason := a.ReadinessOK(); !ok {
		t.Fatalf("ReadinessOK should recover after a successful sync, got reason %q", reason)
	}
}

func TestReadinessOK_BasePathNotAccessible(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.setFilesystemDetected(true)
	a.setQuotaAvailable(true)
	a.recordSyncResult(nil)
	a.nfsBasePath = filepath.Join(t.TempDir(), "does-not-exist")

	ok, reason := a.ReadinessOK()
	if ok {
		t.Fatalf("ReadinessOK should fail when the base path is not accessible")
	}
	if !strings.Contains(reason, "base path not accessible") {
		t.Fatalf("reason = %q, want it to mention the base path", reason)
	}
}

// TestEnsureQuota_RefusesShrinkBelowCurrentUsage guards #14's shrink-guard
// acceptance item: a quota decrease that would put a claim's already
// on-disk usage over the new limit must be refused, not applied, leaving
// the previous quota in force.
func TestEnsureQuota_RefusesShrinkBelowCurrentUsage(t *testing.T) {
	runner, state := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)
	a, pv, client := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS
	ctx := context.Background()

	if err := a.ensureQuota(ctx, pv, 1_000_000); err != nil {
		t.Fatalf("initial ensureQuota: %v", err)
	}

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	state.setUsedBytes(500_000)

	err := a.ensureQuota(ctx, pv, 100_000)
	if err == nil {
		t.Fatalf("expected a shrink below current usage to be refused")
	}
	if !errors.Is(err, errUnsafeShrink) {
		t.Fatalf("expected errUnsafeShrink, got %v", err)
	}

	// appliedQuotas holds the enforced (KB-floored) value, not the raw
	// request -- 1,000,000 bytes floors to 976*1024 = 999,424 for XFS (#90(c)).
	if got := a.appliedQuotas[localPath].enforcedBytes; got != 999_424 {
		t.Fatalf("appliedQuotas after refused shrink = %d, want unchanged 999424", got)
	}

	updated, getErr := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("get pv: %v", getErr)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusFailed {
		t.Fatalf("expected quota status failed, got %q", updated.Annotations[AnnotationQuotaStatus])
	}
}

// TestEnsureQuota_RestartDoesNotBypassShrinkGuard guards a real gap an
// independent review caught: gating the shrink guard on
// appliedQuotas[localPath] (isUpdate/oldQuota) means the guard reads as
// "not an update, don't check" for the first touch of every claim in a
// fresh process, since appliedQuotas is a purely in-memory cache that
// starts empty on every restart -- including a restart where the on-disk
// quota was already lower than current usage before the process even
// started. This builds two independent *QuotaAgent instances sharing
// nothing but the same on-disk directory/projects file and the same fake
// kernel state, exactly like TestSyncAllQuotas_RestartWithFreshCacheReconcilesDriftedQuota
// does for the convergence property -- process 2's appliedQuotas is
// empty, but the real on-disk quota process 1 applied must still be
// visible to the guard.
func TestEnsureQuota_RestartDoesNotBypassShrinkGuard(t *testing.T) {
	runner, state := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)

	pv := newBoundPV("pv-1", "/exports/pvc-1", 1)
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "pvc-1"), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	client := fake.NewSimpleClientset(pv)

	newAgent := func() *QuotaAgent {
		a := NewQuotaAgent(client, base, "/exports", "example.com/nfs")
		a.SetProjectsFile(filepath.Join(base, "projects"))
		a.SetProjidFile(filepath.Join(base, "projid"))
		a.SetStateDir(t.TempDir())
		a.fsType = quota.FSTypeXFS
		return a
	}

	ctx := context.Background()
	writeEmptyProjectMappings(t, newAgent())
	keptTags(t, newAgent(), runner) // the first limit stays in force

	// "Process 1": establishes a real 1,048,576-byte (1MiB, a clean KB
	// multiple so xfs's KB-flooring doesn't shift the value) quota on
	// disk.
	a1 := newAgent()
	if err := a1.ensureQuota(ctx, pv, 1_048_576); err != nil {
		t.Fatalf("process 1 initial apply: %v", err)
	}

	// Real usage that would make a shrink to 100,000 unsafe.
	state.setUsedBytes(500_000)

	// "Process 2": a brand new QuotaAgent -- appliedQuotas starts empty,
	// exactly like a real restart. It has no cached memory of the
	// 1,048,576-byte quota process 1 applied, but the real on-disk quota
	// (via the shared projects/projid files and fake kernel state) still
	// reflects it. primeAppliedQuotasFromDiskOnce is called explicitly
	// here because this test constructs the agent directly instead of
	// going through Run(), which is what actually calls it in production
	// (see agent.go's Run() and priorEnforcedFromDisk's doc comment for
	// why it isn't called lazily from inside ensureQuotaMutated instead).
	a2 := newAgent()
	a2.primeAppliedQuotasFromDiskOnce()
	err := a2.ensureQuota(ctx, pv, 100_000)
	if err == nil {
		t.Fatalf("expected the shrink to be refused even with an empty appliedQuotas cache (restart)")
	}
	if !errors.Is(err, errUnsafeShrink) {
		t.Fatalf("expected errUnsafeShrink, got %v", err)
	}

	state.mu.Lock()
	var onDisk int64
	for _, bytes := range state.applied {
		onDisk = bytes
	}
	state.mu.Unlock()
	if onDisk != 1_048_576 {
		t.Fatalf("on-disk quota after refused restart shrink = %d, want unchanged 1048576", onDisk)
	}
}

// TestEnsureQuota_AllowsShrinkAboveCurrentUsage is the companion regression
// test: a decrease that stays above actual usage is a normal, legitimate
// shrink and must still be applied -- the guard must not over-trigger on
// every decrease, only an unsafe one.
func TestEnsureQuota_AllowsShrinkAboveCurrentUsage(t *testing.T) {
	runner, state := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)
	a, pv, _ := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS
	ctx := context.Background()

	if err := a.ensureQuota(ctx, pv, 1_000_000); err != nil {
		t.Fatalf("initial ensureQuota: %v", err)
	}

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	state.setUsedBytes(1_000)

	if err := a.ensureQuota(ctx, pv, 500_000); err != nil {
		t.Fatalf("expected a safe shrink (well above current usage) to succeed, got %v", err)
	}
	// 500,000 bytes floors to 488*1024 = 499,712 for XFS (#90(c)).
	if got := a.appliedQuotas[localPath].enforcedBytes; got != 499_712 {
		t.Fatalf("appliedQuotas after safe shrink = %d, want 499712", got)
	}
}

// TestEnsureQuota_AllowsGrowThatDoesNotFullyClearOverQuota is the other
// side of the currentEnforced comparison the restart fix introduced: an
// *increase* relative to the current on-disk quota must never be blocked
// just because usage still exceeds it afterward -- the volume was already
// in that state before this apply (the old, even lower, quota already
// couldn't accommodate it), so applying a larger-but-still-insufficient
// quota is strictly an improvement, not a new problem this guard exists to
// prevent. A naive "block whenever used > new enforced" check (without
// comparing against what's currently enforced) would wrongly reject this.
func TestEnsureQuota_AllowsGrowThatDoesNotFullyClearOverQuota(t *testing.T) {
	runner, state := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)
	a, pv, _ := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS
	ctx := context.Background()

	if err := a.ensureQuota(ctx, pv, 100_000); err != nil {
		t.Fatalf("initial ensureQuota: %v", err)
	}

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	// Usage already exceeds the 100,000-byte quota just applied -- project
	// quota doesn't retroactively enforce, so this is a legitimate state.
	state.setUsedBytes(150_000)

	// Prime the startup snapshot here, exactly like Run() does at agent.go's
	// Run() before the first sync -- production always has this populated
	// by the time ensureQuota runs. Without it, this test passes vacuously:
	// a #90(a) regression (gating suspectBrownfield on !isShrink instead of
	// currentEnforced == 0) permanently rejected this exact grow once
	// priorUsageFromDisk held a stale over-quota snapshot, and this test
	// caught nothing because priorUsageFromDisk was empty.
	a.primeAppliedQuotasFromDiskOnce()

	// A grow to 120,000: still below usage, but strictly larger than the
	// 100,000 currently enforced. Must succeed.
	if err := a.ensureQuota(ctx, pv, 120_000); err != nil {
		t.Fatalf("expected a grow that doesn't fully clear an existing over-quota condition to succeed, got %v", err)
	}
	// 120,000 bytes is sent as 117 KiB, which XFS holds as 30 blocks of 4 KiB.
	if got := a.appliedQuotas[localPath].enforcedBytes; got != 122_880 {
		t.Fatalf("appliedQuotas after grow = %d, want 122880", got)
	}
}

// TestEnsureQuota_AllowsShrinkExactlyEqualToCurrentUsage is the exact-
// boundary case: the guard rejects only usage strictly above the enforced
// new limit (`used > enforced`), so a shrink to precisely the current
// usage must still succeed. 524,288 and 1,048,576 are exact KB multiples
// so expectedEnforcedBytes's flooring can't shift the boundary in this
// test.
func TestEnsureQuota_AllowsShrinkExactlyEqualToCurrentUsage(t *testing.T) {
	runner, state := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)
	a, pv, _ := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS
	ctx := context.Background()

	if err := a.ensureQuota(ctx, pv, 1_048_576); err != nil {
		t.Fatalf("initial ensureQuota: %v", err)
	}

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	state.setUsedBytes(524_288)

	if err := a.ensureQuota(ctx, pv, 524_288); err != nil {
		t.Fatalf("expected a shrink exactly equal to current usage to succeed, got %v", err)
	}
	if got := a.appliedQuotas[localPath].enforcedBytes; got != 524_288 {
		t.Fatalf("appliedQuotas after exact-boundary shrink = %d, want 524288", got)
	}
}

// TestCurrentUsageBytes_UnreadableBasePathReturnsNotOK guards the shrink
// guard's fail-open behavior: when the usage report can't be read at all
// (GetDirUsages returns an error), currentUsageBytes must report ok=false
// rather than treating that as zero usage -- ensureQuota's guard condition
// (`ok && used > enforced`) then short-circuits and the shrink proceeds
// instead of being blocked by an unrelated report failure.
func TestCurrentUsageBytes_UnreadableBasePathReturnsNotOK(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.nfsBasePath = filepath.Join(t.TempDir(), "does-not-exist")
	a.fsType = quota.FSTypeXFS

	if _, ok, _ := a.currentUsageBytes(filepath.Join(a.nfsBasePath, "pvc-1")); ok {
		t.Fatalf("expected ok=false when the usage report's base path can't be read")
	}
}

// TestEnsureQuota_BrownfieldDirectoryWithDataRejectsFirstQuota guards #90(a):
// a directory that already holds real data but has never had a quota
// applied gets currentEnforced == 0 (nothing in appliedQuotas or
// priorEnforcedFromDisk), which used to skip the shrink guard entirely and
// let a small hard limit land on it with no warning. priorUsageFromDisk --
// populated by primeAppliedQuotasFromDiskOnce for every path, not only
// quota>0 ones -- gives the guard a reason to suspect this case and pay for
// a live read before deciding, and that live read fails closed (no project
// has ever been associated with this path, so the strict quota report has
// no entry for it) rather than silently letting the apply through.
func TestEnsureQuota_BrownfieldDirectoryWithDataRejectsFirstQuota(t *testing.T) {
	runner, _ := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)

	base := t.TempDir()
	pvcDir := filepath.Join(base, "pvc-1")
	if err := os.MkdirAll(pvcDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Real pre-existing data this agent has never touched -- the brownfield
	// scenario: an existing NFS export brought under agent management, or
	// the agent's first deployment against a server that already has data.
	if err := os.WriteFile(filepath.Join(pvcDir, "existing-data.bin"), make([]byte, 10_000_000), 0644); err != nil {
		t.Fatalf("seed existing data: %v", err)
	}

	pv := newBoundPV("pv-1", "/exports/pvc-1", 1)
	client := fake.NewSimpleClientset(pv)
	a := NewQuotaAgent(client, base, "/exports", "example.com/nfs")
	a.SetProjectsFile(filepath.Join(base, "projects"))
	a.SetProjidFile(filepath.Join(base, "projid"))
	a.SetStateDir(t.TempDir())
	a.fsType = quota.FSTypeXFS
	ctx := context.Background()
	writeEmptyProjectMappings(t, a)

	// Simulate the startup snapshot Run() takes before the first sync --
	// this is what populates priorUsageFromDisk from the real on-disk data,
	// with no quota ever having been applied.
	a.primeAppliedQuotasFromDiskOnce()

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	err := a.ensureQuota(ctx, pv, 1_000_000)
	if err == nil {
		t.Fatalf("expected the first quota apply on a data-holding brownfield directory to be refused")
	}
	if !errors.Is(err, errUnsafeShrink) {
		t.Fatalf("expected errUnsafeShrink, got %v", err)
	}
	if _, exists := a.appliedQuotas[localPath]; exists {
		t.Fatalf("appliedQuotas should have no entry for a rejected first apply")
	}

	updated, getErr := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("get pv: %v", getErr)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusFailed {
		t.Fatalf("expected quota status failed, got %q", updated.Annotations[AnnotationQuotaStatus])
	}
}

// TestEnsureQuota_EmptyBrownfieldDirectoryAppliesWithoutExtraUsageRead is
// the companion case: an empty directory with no prior quota must still
// apply normally -- priorUsageFromDisk records 0 for it, which never
// exceeds any positive requested quota, so ensureQuota has no reason to
// suspect a problem and must not pay for the extra live usage-report call
// on every single first-touch apply. That extra-call cost is exactly what
// TestWatchPVsEventStormAtScale guards against at the syncAllQuotas level;
// this asserts the same property directly against the fake runner's call
// count.
func TestEnsureQuota_EmptyBrownfieldDirectoryAppliesWithoutExtraUsageRead(t *testing.T) {
	runner, _ := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)

	base := t.TempDir()
	pvcDir := filepath.Join(base, "pvc-1")
	if err := os.MkdirAll(pvcDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	pv := newBoundPV("pv-1", "/exports/pvc-1", 1)
	client := fake.NewSimpleClientset(pv)
	a := NewQuotaAgent(client, base, "/exports", "example.com/nfs")
	a.SetProjectsFile(filepath.Join(base, "projects"))
	a.SetProjidFile(filepath.Join(base, "projid"))
	a.SetStateDir(t.TempDir())
	a.fsType = quota.FSTypeXFS
	ctx := context.Background()
	writeEmptyProjectMappings(t, a)

	a.primeAppliedQuotasFromDiskOnce()

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	callsBefore := len(runner.calls)
	if err := a.ensureQuota(ctx, pv, 1_000_000); err != nil {
		t.Fatalf("expected apply on an empty brownfield directory to succeed, got %v", err)
	}
	// A normal apply+verify flow is exactly 3 runner calls (xfs_quota
	// project -s, xfs_quota limit -p, xfs_quota report for the read-back
	// verification). A 4th call would mean the shrink guard's live usage
	// read fired even though there was nothing to suspect.
	if got := len(runner.calls) - callsBefore; got != 3 {
		t.Fatalf("runner calls for this apply = %d, want 3 (no extra usage read)", got)
	}
	// 1,000,000 bytes floors to 976*1024 = 999,424 for XFS.
	if got := a.appliedQuotas[localPath].enforcedBytes; got != 999_424 {
		t.Fatalf("appliedQuotas after apply = %d, want 999424", got)
	}
}

// TestEnsureQuota_RejectsShrinkWhenUsageReportFails guards #90(b): a failure
// to read back the current on-disk usage must REJECT the apply, not let it
// through. Before the fix, currentUsageBytes silently substituted
// GetDirUsages' apparent-size fallback on any report failure, so ok=true
// with an unrelated value was returned instead of ok=false, and the guard
// trusted it -- report failures never actually blocked anything.
func TestEnsureQuota_RejectsShrinkWhenUsageReportFails(t *testing.T) {
	state := &xfsQuotaState{}
	// Single-goroutine test (ensureQuota never runs the fake runner from a
	// separate goroutine), so a plain bool captured by the closure below is
	// enough -- no atomic/mutex needed.
	reportShouldFail := false
	runner := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		switch name {
		case "findmnt":
			return []byte("xfs\n"), nil
		case "xfs_quota":
			if len(args) > 0 && args[0] == "-V" {
				return []byte("xfs_quota version 1.0"), nil
			}
			if len(args) >= 3 && args[1] == "-c" {
				if strings.HasPrefix(args[2], "report") && reportShouldFail {
					return nil, errors.New("simulated report failure")
				}
				if out, ok := state.handle(args[2]); ok {
					return out, nil
				}
			}
			return []byte(xfsStateOutput("ON")), nil
		default:
			return []byte(""), nil
		}
	}}
	withFakeRunner(t, runner)

	a, pv, client := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS
	ctx := context.Background()

	if err := a.ensureQuota(ctx, pv, 1_000_000); err != nil {
		t.Fatalf("initial ensureQuota: %v", err)
	}
	localPath := a.nfsPathToLocal("/exports/pvc-1")

	reportShouldFail = true
	err := a.ensureQuota(ctx, pv, 100_000)
	if err == nil {
		t.Fatalf("expected a shrink attempt during a report failure to be refused")
	}
	if !errors.Is(err, errUnsafeShrink) {
		t.Fatalf("expected errUnsafeShrink, got %v", err)
	}
	// Unchanged: the earlier 1,000,000-byte apply floors to 999,424.
	if got := a.appliedQuotas[localPath].enforcedBytes; got != 999_424 {
		t.Fatalf("appliedQuotas after refused shrink = %d, want unchanged 999424", got)
	}

	updated, getErr := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("get pv: %v", getErr)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusFailed {
		t.Fatalf("expected quota status failed, got %q", updated.Annotations[AnnotationQuotaStatus])
	}
}

// TestEnsureQuota_SubKBRequestWithinSameKBBucketIsNoOp guards #90(c), but
// -- unlike an earlier version of this test named for "not misclassified as
// a shrink" -- is honest that it exercises the cache short-circuit at the
// top of ensureQuota (`existingQuota == enforcedBytes` -> return early), not
// the shrink guard: 1,000,000,000 and 1,000,000,200 both give the same
// 1,000,001,536-byte XFS enforced value, so the second call's enforcedBytes
// exactly matches the cached appliedQuotas entry and ensureQuota returns
// before ever reaching isShrink/suspectBrownfield. Before the fix,
// appliedQuotas stored the raw 1,000,000,000 request instead of the
// enforced value, so this same pair of requests missed the short-circuit
// entirely and fell through into the guard, where the floored second
// request compared as *less than* the raw first one and was misclassified
// as an unsafe shrink. See TestEnsureQuota_SubKBDeltaAcrossKBBoundaryReachesShrinkGuard
// for a sub-KB delta that actually reaches the guard.
func TestEnsureQuota_SubKBRequestWithinSameKBBucketIsNoOp(t *testing.T) {
	runner, _ := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)
	a, pv, client := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS
	ctx := context.Background()

	if err := a.ensureQuota(ctx, pv, 1_000_000_000); err != nil {
		t.Fatalf("initial ensureQuota: %v", err)
	}
	localPath := a.nfsPathToLocal("/exports/pvc-1")
	if got := a.appliedQuotas[localPath].enforcedBytes; got != 1_000_001_536 {
		t.Fatalf("appliedQuotas after initial apply = %d, want 1000001536", got)
	}

	callsBefore := len(runner.calls)
	mutated, err := a.ensureQuotaMutated(ctx, pv, 1_000_000_200)
	if err != nil {
		if errors.Is(err, errUnsafeShrink) {
			t.Fatalf("sub-KB request within the same KB bucket was misclassified as an unsafe shrink: %v", err)
		}
		t.Fatalf("expected a no-op within the same KB bucket to succeed, got %v", err)
	}
	if mutated {
		t.Fatalf("expected the cache short-circuit to report no mutation")
	}
	// No runner calls at all: proves this returned via the early cache-hit
	// check, not by running applyQuota/verifyQuotaOnDisk (which would be a
	// legitimate but different way to end up unchanged) or by reaching the
	// guard's live usage read.
	if got := len(runner.calls) - callsBefore; got != 0 {
		t.Fatalf("runner calls for the no-op = %d, want 0 (short-circuit, no guard, no apply)", got)
	}
	if got := a.appliedQuotas[localPath].enforcedBytes; got != 1_000_001_536 {
		t.Fatalf("appliedQuotas after no-op = %d, want unchanged 1000001536", got)
	}

	updated, getErr := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("get pv: %v", getErr)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusApplied {
		t.Fatalf("expected quota status to remain applied, got %q", updated.Annotations[AnnotationQuotaStatus])
	}
}

// TestEnsureQuota_SubKBDeltaAcrossKBBoundaryReachesShrinkGuard is
// TestEnsureQuota_SubKBRequestWithinSameKBBucketIsNoOp's companion: a sub-KB
// raw delta that crosses a KB boundary at the end of a 4 KiB block produces a
// real, if small (one block), decrease in the enforced value -- unlike the
// same-bucket case, enforcedBytes here does NOT match the cached
// appliedQuotas entry, so ensureQuota's cache short-circuit does not fire
// and the request actually reaches isShrink/the live usage read. This
// proves the guard compares enforced-to-enforced correctly even when the
// raw byte delta driving that change is smaller than a kilobyte.
func TestEnsureQuota_SubKBDeltaAcrossKBBoundaryReachesShrinkGuard(t *testing.T) {
	runner, state := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)
	a, pv, client := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS
	ctx := context.Background()

	// 1,000,002,600 is sent as 976565 KiB, held as 244142 blocks = 1,000,005,632.
	if err := a.ensureQuota(ctx, pv, 1_000_002_600); err != nil {
		t.Fatalf("initial ensureQuota: %v", err)
	}
	localPath := a.nfsPathToLocal("/exports/pvc-1")
	if got := a.appliedQuotas[localPath].enforcedBytes; got != 1_000_005_632 {
		t.Fatalf("appliedQuotas after initial apply = %d, want 1000005632", got)
	}

	// Usage sits exactly at the old 1,000,005,632-byte enforced limit --
	// legitimate under the current quota, not yet over it.
	state.setUsedBytes(1_000_005_632)

	// 1,000,002,500 is only 100 bytes less than 1,000,002,600 (sub-KB), but is
	// sent as 976564 KiB = 244141 blocks = 1,000,001,536, one block below the
	// cached 1,000,005,632, so this is a real (if minimal) enforced shrink
	// and must reach the guard, not the short-circuit.
	err := a.ensureQuota(ctx, pv, 1_000_002_500)
	if err == nil {
		t.Fatalf("expected the guard to reject: usage (1,000,005,632) exceeds the new 1,000,001,536-byte enforced limit")
	}
	if !errors.Is(err, errUnsafeShrink) {
		t.Fatalf("expected errUnsafeShrink, got %v", err)
	}
	if got := a.appliedQuotas[localPath].enforcedBytes; got != 1_000_005_632 {
		t.Fatalf("appliedQuotas after refused shrink = %d, want unchanged 1000005632", got)
	}

	updated, getErr := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("get pv: %v", getErr)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusFailed {
		t.Fatalf("expected quota status failed, got %q", updated.Annotations[AnnotationQuotaStatus])
	}
}

// TestSyncAllQuotas_APIListFailureMutatesNothing guards #11's "Kubernetes
// API 장애... 발생해도 stale state만으로 destructive action을 하지 않는다"
// acceptance item for the periodic sync path: when the PV list call itself
// fails, syncAllQuotas must return the error immediately rather than
// falling through with a stale or empty PV list -- which would look
// exactly like "every previously-tracked PV disappeared" to
// pruneAppliedQuotas. Confirms both the returned error and that no cached
// state was touched.
func TestSyncAllQuotas_APIListFailureMutatesNothing(t *testing.T) {
	withFakeRunner(t, xfsHappyRunner())
	a, pv, _ := ensureQuotaFixture(t, 1)
	a.fsType = quota.FSTypeXFS
	ctx := context.Background()

	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("seed ensureQuota: %v", err)
	}
	localPath := a.nfsPathToLocal("/exports/pvc-1")
	before := a.appliedQuotas[localPath].enforcedBytes
	if before == 0 {
		t.Fatalf("expected a seeded appliedQuotas entry")
	}

	a.client.(*fake.Clientset).PrependReactor("list", "persistentvolumes", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("simulated API server outage")
	})

	if err := a.syncAllQuotas(ctx); err == nil {
		t.Fatalf("expected syncAllQuotas to return the List() error, got nil")
	}
	if got := a.appliedQuotas[localPath].enforcedBytes; got != before {
		t.Fatalf("appliedQuotas changed on a List() failure: got %d, want unchanged %d", got, before)
	}
}

// TestSyncAllQuotas_RestartWithFreshCacheReconcilesDriftedQuota guards
// #10's "startup detects metadata/quota mismatch and converges to desired
// state" acceptance item. appliedQuotas is purely in-memory, so a process
// restart always starts with an empty cache; ensureQuotaMutated's cache-hit
// fast path only fires on an *existing* entry that matches, so an empty
// cache guarantees the very first post-restart sync cycle re-applies every
// PV from its own desired state -- convergence falls out of that
// unconditionally, with no separate "was there drift" detection step
// needed. This proves the property end-to-end: a second, independently
// constructed *QuotaAgent (nothing shared with the first except the same
// on-disk directory and fake kernel state, exactly like a real restart)
// must repair a quota that drifted out-of-band while the first "process"
// was down.
func TestSyncAllQuotas_RestartWithFreshCacheReconcilesDriftedQuota(t *testing.T) {
	runner, state := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)

	pv := newBoundPV("pv-1", "/exports/pvc-1", 1)
	pv.Annotations = map[string]string{"pv.kubernetes.io/provisioned-by": "example.com/nfs"}
	client := fake.NewSimpleClientset(pv)
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "pvc-1"), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	newAgent := func() *QuotaAgent {
		a := NewQuotaAgent(client, base, "/exports", "example.com/nfs")
		a.SetProjectsFile(filepath.Join(base, "projects"))
		a.SetProjidFile(filepath.Join(base, "projid"))
		a.SetStateDir(t.TempDir())
		a.fsType = quota.FSTypeXFS
		return a
	}

	ctx := context.Background()

	// "Process 1": normal startup, applies the PV's 1Gi capacity.
	a1 := newAgent()
	if err := a1.syncAllQuotas(ctx); err != nil {
		t.Fatalf("syncAllQuotas (process 1): %v", err)
	}
	localPath := a1.nfsPathToLocal("/exports/pvc-1")
	if got := a1.appliedQuotas[localPath].enforcedBytes; got != oneGiBytes {
		t.Fatalf("applied quota after process 1 = %d, want %d", got, oneGiBytes)
	}

	// Process 1 is now gone (crash, restart, redeploy). While it's down,
	// someone changes the on-disk quota directly, bypassing the agent
	// entirely -- exactly what an out-of-band xfs_quota invocation would
	// do.
	state.mu.Lock()
	for id := range state.applied {
		state.applied[id] = oneGiBytes / 2
	}
	state.mu.Unlock()

	// "Process 2": a brand new QuotaAgent sharing nothing with a1 except
	// the same on-disk directory/projects file and the same fake kernel
	// state -- appliedQuotas starts empty, exactly like a real restart.
	a2 := newAgent()
	if err := a2.syncAllQuotas(ctx); err != nil {
		t.Fatalf("syncAllQuotas (process 2, first cycle): %v", err)
	}
	if got := a2.appliedQuotas[localPath].enforcedBytes; got != oneGiBytes {
		t.Fatalf("appliedQuotas after restart = %d, want %d (restart must converge to desired state)", got, oneGiBytes)
	}

	state.mu.Lock()
	var onDisk int64
	for _, bytes := range state.applied {
		onDisk = bytes
	}
	state.mu.Unlock()
	if onDisk != oneGiBytes {
		t.Fatalf("on-disk quota after restart = %d, want %d -- restart must repair drift introduced while the agent was down", onDisk, oneGiBytes)
	}
}

// TestPrime_ReportErrorDoesNotMarkPrimed guards #93: a report failure at
// prime time must leave the agent unprimed (ShrinkGuardPrimed() == false)
// and priorUsageFromDisk empty -- not silently marked primed off an empty
// result, which is exactly what GetDirUsages (unlike GetDirUsagesStrict)
// would do by swallowing the error. Deliberate breakage: routing
// primeAppliedQuotasFromDiskOnce through status.GetDirUsages instead of
// status.GetDirUsagesStrict makes this fail, since the error vanishes and
// the map fills anyway.
func TestPrime_ReportErrorDoesNotMarkPrimed(t *testing.T) {
	withFakeRunner(t, &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		switch name {
		case "xfs_quota":
			return nil, errors.New("simulated xfs_quota report failure")
		default:
			return []byte(""), nil
		}
	}})

	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "pvc-1"), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	a := NewQuotaAgent(fake.NewSimpleClientset(), base, "/exports", "example.com/nfs")
	a.SetProjectsFile(filepath.Join(base, "projects"))
	a.SetProjidFile(filepath.Join(base, "projid"))
	a.SetStateDir(t.TempDir())
	a.fsType = quota.FSTypeXFS

	a.primeAppliedQuotasFromDiskOnce()

	if a.ShrinkGuardPrimed() {
		t.Fatalf("expected ShrinkGuardPrimed() == false after a report failure")
	}
	if got := a.ShrinkGuardPrimeFailures(); got != 1 {
		t.Fatalf("ShrinkGuardPrimeFailures() = %d, want 1", got)
	}
	a.mu.Lock()
	n := len(a.priorUsageFromDisk)
	a.mu.Unlock()
	if n != 0 {
		t.Fatalf("priorUsageFromDisk has %d entries after a failed prime, want 0", n)
	}
}

// TestPrime_MappingFileReadErrorDoesNotMarkPrimed guards the strict report
// contract's other failure mode: a successfully executed quota command is
// still not a trustworthy snapshot if its configured project mapping cannot
// be read. Priming from that empty mapping would falsely classify a
// brownfield node as known-empty and disable the retry path.
func TestPrime_MappingFileReadErrorDoesNotMarkPrimed(t *testing.T) {
	withFakeRunner(t, &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		if name == "xfs_quota" {
			return []byte("Project ID   Used   Soft   Hard   Warn/Grace\n#pvc-1     1      0      2    00 [------]\n"), nil
		}
		return []byte(""), nil
	}})

	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "pvc-1"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	a := NewQuotaAgent(fake.NewSimpleClientset(), base, "/exports", "example.com/nfs")
	// os.ReadFile on a directory fails regardless of test-process UID, making
	// this regression hermetic even when tests run as root.
	a.SetProjectsFile(base)
	a.SetProjidFile(filepath.Join(base, "projid"))
	a.SetStateDir(t.TempDir())
	a.fsType = quota.FSTypeXFS
	if err := os.WriteFile(a.projidFile, nil, 0o644); err != nil {
		t.Fatalf("write projid: %v", err)
	}

	a.primeAppliedQuotasFromDiskOnce()

	if a.ShrinkGuardPrimed() {
		t.Fatal("expected mapping-file read error to leave shrink guard unprimed")
	}
	if got := a.ShrinkGuardPrimeFailures(); got != 1 {
		t.Fatalf("ShrinkGuardPrimeFailures() = %d, want 1", got)
	}
}

// TestPrime_RetriesAfterStartupReportFailure guards #93's actual fix: a
// report failure at the Run()-time prime attempt must not be permanent --
// a later syncAllQuotas cycle retries and, once the report is readable
// again, primes successfully. Deliberate breakage: restoring the old
// sync.Once-guarded prime makes this fail, since a.primed would already be
// considered "attempted" after the first failing call and never retry.
func TestPrime_RetriesAfterStartupReportFailure(t *testing.T) {
	var mu sync.Mutex
	reportCalls := 0
	runner := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		switch name {
		case "findmnt":
			return []byte("xfs\n"), nil
		case "xfs_quota":
			if len(args) > 0 && args[0] == "-V" {
				return []byte("xfs_quota version 1.0"), nil
			}
			if len(args) >= 3 && args[1] == "-c" && strings.HasPrefix(args[2], "report") {
				mu.Lock()
				reportCalls++
				n := reportCalls
				mu.Unlock()
				if n == 1 {
					return nil, errors.New("simulated startup report failure")
				}
				return []byte("Project ID   Used   Soft   Hard   Warn/Grace\n"), nil
			}
			return []byte(xfsStateOutput("ON")), nil
		default:
			return []byte(""), nil
		}
	}}
	withFakeRunner(t, runner)

	base := t.TempDir()
	pvcDir := filepath.Join(base, "pvc-1")
	if err := os.MkdirAll(pvcDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	// Real pre-existing data, large enough that a 1,000,000-byte request
	// would be an unsafe brownfield shrink once the guard can see it.
	if err := os.WriteFile(filepath.Join(pvcDir, "existing-data.bin"), make([]byte, 10_000_000), 0644); err != nil {
		t.Fatalf("seed existing data: %v", err)
	}

	pv := &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "pv-1"},
		Spec: v1.PersistentVolumeSpec{
			Capacity:               v1.ResourceList{v1.ResourceStorage: *resource.NewQuantity(1_000_000, resource.DecimalSI)},
			PersistentVolumeSource: v1.PersistentVolumeSource{NFS: &v1.NFSVolumeSource{Server: "nfs.example.com", Path: "/exports/pvc-1"}},
			ClaimRef:               &v1.ObjectReference{Namespace: "default", Name: "pv-1-claim"},
		},
		Status: v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
	}
	client := fake.NewSimpleClientset(pv)
	a := NewQuotaAgent(client, base, "/exports", "example.com/nfs")
	a.SetProjectsFile(filepath.Join(base, "projects"))
	a.SetProjidFile(filepath.Join(base, "projid"))
	a.SetStateDir(t.TempDir())
	a.fsType = quota.FSTypeXFS
	a.processAllNFS = true
	ctx := context.Background()
	writeEmptyProjectMappings(t, a)

	// Simulates Run()'s startup call, which fails (reportCalls == 1).
	a.primeAppliedQuotasFromDiskOnce()
	if a.ShrinkGuardPrimed() {
		t.Fatalf("expected unprimed after a failing startup attempt")
	}

	// A later syncAllQuotas cycle retries the prime at its top and
	// succeeds (reportCalls == 2), then processes pv-1 with the
	// now-populated brownfield snapshot.
	if err := a.syncAllQuotas(ctx); err != nil {
		t.Fatalf("syncAllQuotas: %v", err)
	}
	if !a.ShrinkGuardPrimed() {
		t.Fatalf("expected ShrinkGuardPrimed() == true after syncAllQuotas retried the prime")
	}

	localPath := a.nfsPathToLocal("/exports/pvc-1")
	if _, exists := a.appliedQuotas[localPath]; exists {
		t.Fatalf("expected the brownfield apply to be rejected once the guard was primed, but appliedQuotas has an entry")
	}
	updated, err := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusFailed {
		t.Fatalf("expected quota status failed once primed detected the brownfield claim, got %q", updated.Annotations[AnnotationQuotaStatus])
	}
}

// TestPrime_DoesNotRefetchOnceSuccessful guards the cost assumption
// TestWatchPVsEventStormAtScale encodes at scale: once primed, a later
// syncAllQuotas cycle must not issue any extra runner calls for the prime
// itself -- it's a single a.mu check now, not a repeated report fetch.
func TestPrime_DoesNotRefetchOnceSuccessful(t *testing.T) {
	runner, _ := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)

	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "pvc-1"), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	pv := newBoundPV("pv-1", "/exports/pvc-1", 1)
	client := fake.NewSimpleClientset(pv)
	a := NewQuotaAgent(client, base, "/exports", "example.com/nfs")
	a.SetProjectsFile(filepath.Join(base, "projects"))
	a.SetProjidFile(filepath.Join(base, "projid"))
	a.SetStateDir(t.TempDir())
	a.fsType = quota.FSTypeXFS
	ctx := context.Background()
	writeEmptyProjectMappings(t, a)

	if err := a.syncAllQuotas(ctx); err != nil {
		t.Fatalf("first syncAllQuotas: %v", err)
	}
	if !a.ShrinkGuardPrimed() {
		t.Fatalf("expected primed after the first syncAllQuotas cycle")
	}
	callsAfterFirst := len(runner.calls)

	if err := a.syncAllQuotas(ctx); err != nil {
		t.Fatalf("second syncAllQuotas: %v", err)
	}
	callsAfterSecond := len(runner.calls)

	// pv-1 is already cached from the first cycle (an exact-match cache
	// hit costs zero runner calls of its own), so the second cycle runs only
	// its one enforcement probe; anything else means the prime re-fetched a
	// report it didn't need to.
	second := runner.calls[callsAfterFirst:callsAfterSecond]
	if len(second) != 1 || !slices.Contains(second[0].args, "state -p") {
		t.Fatalf("runner calls in second syncAllQuotas cycle = %+v, want only the enforcement probe (no re-prime, cached apply)", second)
	}
}

// TestPrime_UnprimedIsFailOpenAndObservable documents the honest window
// this design accepts: while unprimed, a brownfield apply is silently
// accepted (fail-open, not fail-closed -- see primeAppliedQuotasFromDiskOnce's
// doc comment for why), and that state is observable via ShrinkGuardPrimed
// rather than indistinguishable from "everything is fine."
func TestPrime_UnprimedIsFailOpenAndObservable(t *testing.T) {
	runner, _ := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)

	base := t.TempDir()
	pvcDir := filepath.Join(base, "pvc-1")
	if err := os.MkdirAll(pvcDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pvcDir, "existing-data.bin"), make([]byte, 10_000_000), 0644); err != nil {
		t.Fatalf("seed existing data: %v", err)
	}

	pv := newBoundPV("pv-1", "/exports/pvc-1", 1)
	client := fake.NewSimpleClientset(pv)
	a := NewQuotaAgent(client, base, "/exports", "example.com/nfs")
	a.SetProjectsFile(filepath.Join(base, "projects"))
	a.SetProjidFile(filepath.Join(base, "projid"))
	a.SetStateDir(t.TempDir())
	a.fsType = quota.FSTypeXFS
	ctx := context.Background()

	if a.ShrinkGuardPrimed() {
		t.Fatalf("expected unprimed before any prime attempt")
	}

	// No primeAppliedQuotasFromDiskOnce call at all -- the unprimed window
	// this test documents.
	if err := a.ensureQuota(ctx, pv, 1_000_000); err != nil {
		t.Fatalf("expected the brownfield apply to be accepted while unprimed (fail-open), got %v", err)
	}
	if a.ShrinkGuardPrimed() {
		t.Fatalf("ensureQuota must not itself prime the guard")
	}
}

// brownfieldPV builds a bound PV requesting capacityBytes, plus a local
// directory pre-seeded with existingDataBytes of real data -- the
// brownfield shrink-guard scenario, with an arbitrary (not necessarily
// Gi-multiple) capacity so a test can pick a value below existingDataBytes.
func brownfieldPV(t *testing.T, base, name string, capacityBytes, existingDataBytes int64) (*v1.PersistentVolume, string) {
	t.Helper()
	nfsPath := "/exports/" + name
	localPath := filepath.Join(base, name)
	if err := os.MkdirAll(localPath, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if existingDataBytes > 0 {
		if err := os.WriteFile(filepath.Join(localPath, "existing-data.bin"), make([]byte, existingDataBytes), 0644); err != nil {
			t.Fatalf("seed existing data: %v", err)
		}
	}
	pv := &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.PersistentVolumeSpec{
			Capacity:               v1.ResourceList{v1.ResourceStorage: *resource.NewQuantity(capacityBytes, resource.DecimalSI)},
			PersistentVolumeSource: v1.PersistentVolumeSource{NFS: &v1.NFSVolumeSource{Server: "nfs.example.com", Path: nfsPath}},
			ClaimRef:               &v1.ObjectReference{Namespace: "default", Name: name + "-claim"},
		},
		Status: v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
	}
	return pv, localPath
}

// TestSyncAllQuotas_ReusesOneUsageReportAcrossBrownfieldPVs guards #92's
// headline case: three brownfield PVs (each rejected -- no project ID has
// ever been associated with any of them, so a live report can never find
// them) must cost exactly one usage-report subprocess call for the whole
// pass, not three, since every rejection answers from the same
// pass-scoped membership memo after the first.
func TestSyncAllQuotas_ReusesOneUsageReportAcrossBrownfieldPVs(t *testing.T) {
	runner, _ := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)

	base := t.TempDir()
	var pvs []*v1.PersistentVolume
	var objs []runtime.Object
	for i := 0; i < 3; i++ {
		pv, _ := brownfieldPV(t, base, fmt.Sprintf("pv-brown-%d", i), 1_000_000, 10_000_000)
		pvs = append(pvs, pv)
		objs = append(objs, pv)
	}

	client := fake.NewSimpleClientset(objs...)
	a := NewQuotaAgent(client, base, "/exports", "example.com/nfs")
	a.SetProjectsFile(filepath.Join(base, "projects"))
	a.SetProjidFile(filepath.Join(base, "projid"))
	a.SetStateDir(t.TempDir())
	a.fsType = quota.FSTypeXFS
	a.processAllNFS = true
	ctx := context.Background()
	writeEmptyProjectMappings(t, a)

	// Pre-prime so syncAllQuotas' own top-of-cycle retry call (#93) is a
	// no-op and doesn't add its own report fetch to the count below.
	a.primeAppliedQuotasFromDiskOnce()

	callsBefore := countReportCalls(runner.calls)
	if err := a.syncAllQuotas(ctx); err != nil {
		t.Fatalf("syncAllQuotas: %v", err)
	}
	if got := countReportCalls(runner.calls) - callsBefore; got != 1 {
		t.Fatalf("report calls for the pass = %d, want exactly 1 (memoized across all 3 brownfield PVs)", got)
	}

	for i, pv := range pvs {
		localPath := a.nfsPathToLocal(fmt.Sprintf("/exports/pv-brown-%d", i))
		if _, exists := a.appliedQuotas[localPath]; exists {
			t.Fatalf("pv-brown-%d: expected the brownfield apply to be rejected", i)
		}
		updated, err := client.CoreV1().PersistentVolumes().Get(ctx, pv.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get pv: %v", err)
		}
		if updated.Annotations[AnnotationQuotaStatus] != QuotaStatusFailed {
			t.Fatalf("pv-brown-%d: expected quota status failed, got %q", i, updated.Annotations[AnnotationQuotaStatus])
		}
	}
}

// TestSyncAllQuotas_PresentPathStillGetsLiveUsageRead guards the other half
// of #92: a path PRESENT in the usage report (a real shrink candidate, not
// a brownfield claim) must still fall through to its own live
// currentUsageBytes read on top of the pass's one memo fetch -- the memo
// only ever answers ABSENCE, so every approving decision's freshness stays
// exactly what it was before #92.
func TestSyncAllQuotas_PresentPathStillGetsLiveUsageRead(t *testing.T) {
	runner, state := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)

	base := t.TempDir()
	pvShrink, shrinkPath := brownfieldPV(t, base, "pv-shrink", 2_000_000, 0)
	pvBrownfield, _ := brownfieldPV(t, base, "pv-brownfield", 1_000_000, 10_000_000)

	client := fake.NewSimpleClientset(pvShrink, pvBrownfield)
	a := NewQuotaAgent(client, base, "/exports", "example.com/nfs")
	a.SetProjectsFile(filepath.Join(base, "projects"))
	a.SetProjidFile(filepath.Join(base, "projid"))
	a.SetStateDir(t.TempDir())
	a.fsType = quota.FSTypeXFS
	a.processAllNFS = true
	ctx := context.Background()

	writeEmptyProjectMappings(t, a)
	keptTags(t, a, runner) // pv-shrink's limit is in force

	// Seed pv-shrink's real, already-applied on-disk quota -- this is what
	// puts its path into the usage report at all.
	if err := a.ensureQuota(ctx, pvShrink, 0); err != nil {
		t.Fatalf("seed pv-shrink initial apply: %v", err)
	}
	// Real usage that makes a shrink to 500,000 unsafe.
	state.setUsedBytes(1_500_000)
	pvShrinkShrunk := pvShrink.DeepCopy()
	pvShrinkShrunk.Spec.Capacity = v1.ResourceList{v1.ResourceStorage: *resource.NewQuantity(500_000, resource.DecimalSI)}
	if _, err := client.CoreV1().PersistentVolumes().Update(ctx, pvShrinkShrunk, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update pv-shrink capacity: %v", err)
	}

	a.primeAppliedQuotasFromDiskOnce()

	callsBefore := countReportCalls(runner.calls)
	if err := a.syncAllQuotas(ctx); err != nil {
		t.Fatalf("syncAllQuotas: %v", err)
	}
	if got := countReportCalls(runner.calls) - callsBefore; got != 2 {
		t.Fatalf("report calls for the pass = %d, want exactly 2 (one memo fetch + one live read for the present path)", got)
	}

	// The shrink must have been rejected against the LIVE value
	// (1,500,000), not silently allowed through -- appliedQuotas must
	// still hold the original quota, unchanged.
	wantEnforced := uint64(quota.ExpectedEnforcedBytes(quota.FSTypeXFS, 2_000_000, testBlockSize))
	if got := uint64(a.appliedQuotas[shrinkPath].enforcedBytes); got != wantEnforced {
		t.Fatalf("appliedQuotas[pv-shrink] = %d, want unchanged %d (rejected shrink must not overwrite the prior quota)", got, wantEnforced)
	}
}

// TestUsageMemoFetchErrorStillRejects guards #92's error path: when the
// pass-scoped usage-report memo itself failed to fetch, the guard must
// still reject (never treat "we couldn't check" as "safe to proceed"), and
// a brownfield claim must still get the priorUsage-naming message from
// suspectBrownfield, not the generic one -- the guard's existing message
// switch is untouched by #92.
func TestUsageMemoFetchErrorStillRejects(t *testing.T) {
	runner, _ := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)

	base := t.TempDir()
	pv, _ := brownfieldPV(t, base, "pv-1", 1_000_000, 10_000_000)
	client := fake.NewSimpleClientset(pv)
	a := NewQuotaAgent(client, base, "/exports", "example.com/nfs")
	a.SetProjectsFile(filepath.Join(base, "projects"))
	a.SetProjidFile(filepath.Join(base, "projid"))
	a.SetStateDir(t.TempDir())
	a.fsType = quota.FSTypeXFS
	writeEmptyProjectMappings(t, a)

	// The startup prime succeeds (so suspectBrownfield can fire); only
	// this pass's own usage-report memo fetch is simulated as failed.
	a.primeAppliedQuotasFromDiskOnce()
	if !a.ShrinkGuardPrimed() {
		t.Fatalf("expected the guard to be primed before exercising the memo error path")
	}

	snap := &passUsageSnapshot{fetched: true, err: errors.New("simulated memoized report failure")}
	_, err := a.ensureQuotaMutatedWith(context.Background(), pv, 0, snap, nil)
	if !errors.Is(err, errUnsafeShrink) {
		t.Fatalf("expected errUnsafeShrink, got %v", err)
	}
	if !strings.Contains(err.Error(), "no project quota associated with it yet") {
		t.Fatalf("expected the brownfield-specific message to be preserved on a memoized fetch error, got: %v", err)
	}
}
