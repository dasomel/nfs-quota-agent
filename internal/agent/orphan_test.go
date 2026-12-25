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
	"syscall"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/ui"
)

func TestTrackOrphan(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.orphanGracePeriod = time.Hour
	dir := t.TempDir()

	now := time.Now()
	info := a.trackOrphan(dir, "dirname", now)
	if info.CanDelete {
		t.Fatalf("freshly seen orphan should not be deletable yet")
	}
	if _, ok := a.orphanLastSeen[dir]; !ok {
		t.Fatalf("expected orphan to be tracked in orphanLastSeen")
	}

	// Simulate it having been seen well beyond the grace period.
	later := now.Add(2 * time.Hour)
	info2 := a.trackOrphan(dir, "dirname", later)
	if !info2.CanDelete {
		t.Fatalf("orphan past grace period should be deletable")
	}
}

func TestFindOrphans(t *testing.T) {
	pv := newBoundPV("pv-known", "/exports/known-flat", 1)
	client := fake.NewSimpleClientset(pv)
	a := newTestAgent(t, client)
	a.nfsServerPath = "/exports"
	a.orphanGracePeriod = time.Hour

	base := a.nfsBasePath
	for _, dir := range []string{"known-flat", "orphan-flat", filepath.Join("ns1", "orphan-sub"), ".hidden", "projects", "projid"} {
		if err := os.MkdirAll(filepath.Join(base, dir), 0755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
	// projects/projid are real files in production, not directories, but the
	// orphan scanner should skip them by name regardless of type.
	if err := os.WriteFile(filepath.Join(base, "regularfile"), []byte("x"), 0644); err != nil {
		t.Fatalf("write file: %v", err)
	}

	orphans := a.findOrphans(context.Background())

	var names []string
	for _, o := range orphans {
		names = append(names, o.DirName)
	}
	joined := strings.Join(names, ",")

	if strings.Contains(joined, "known-flat") {
		t.Fatalf("known-flat should not be reported as orphan, got %v", names)
	}
	if !strings.Contains(joined, "orphan-flat") {
		t.Fatalf("expected orphan-flat to be reported as orphan, got %v", names)
	}
	if !strings.Contains(joined, "orphan-sub") {
		t.Fatalf("expected nested orphan-sub to be reported as orphan, got %v", names)
	}
	if strings.Contains(joined, "projects") || strings.Contains(joined, "projid") || strings.Contains(joined, ".hidden") {
		t.Fatalf("reserved/hidden entries must never be reported as orphans, got %v", names)
	}
}

func TestGetOrphansWrapsFindOrphans(t *testing.T) {
	pv := newBoundPV("pv-known", "/exports/known", 1)
	client := fake.NewSimpleClientset(pv)
	a := newTestAgent(t, client)
	a.nfsServerPath = "/exports"

	if err := os.MkdirAll(filepath.Join(a.nfsBasePath, "orphan-x"), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	orphans := a.GetOrphans(context.Background())
	if len(orphans) != 1 || orphans[0].DirName != "orphan-x" {
		t.Fatalf("unexpected orphans: %+v", orphans)
	}
}

func TestCleanupOrphansDryRun(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.cleanupDryRun = true
	a.orphanGracePeriod = 0 // everything is immediately eligible

	orphanDir := filepath.Join(a.nfsBasePath, "orphan-dry")
	if err := os.MkdirAll(orphanDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	a.cleanupOrphans(context.Background())

	if _, err := os.Stat(orphanDir); err != nil {
		t.Fatalf("dry-run must not remove the orphan directory: %v", err)
	}
}

func TestCleanupOrphansStillInGracePeriod(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.cleanupDryRun = false
	a.orphanGracePeriod = time.Hour // fresh orphans won't qualify yet

	orphanDir := filepath.Join(a.nfsBasePath, "orphan-fresh")
	if err := os.MkdirAll(orphanDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	a.cleanupOrphans(context.Background())

	if _, err := os.Stat(orphanDir); err != nil {
		t.Fatalf("orphan still in grace period must not be removed: %v", err)
	}
}

func TestCleanupOrphansRemovesEligible(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.cleanupDryRun = false
	a.orphanGracePeriod = 0

	orphanDir := filepath.Join(a.nfsBasePath, "orphan-real")
	if err := os.MkdirAll(orphanDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	auditPath := filepath.Join(t.TempDir(), "audit.log")
	logger, err := audit.NewLogger(audit.Config{Enabled: true, FilePath: auditPath, NodeName: "n", AgentID: "a"})
	if err != nil {
		t.Fatalf("NewLogger: %v", err)
	}
	a.SetAuditLogger(logger)

	a.cleanupOrphans(context.Background())

	if _, err := os.Stat(orphanDir); !os.IsNotExist(err) {
		t.Fatalf("eligible orphan should have been removed, stat err = %v", err)
	}
	data, err := os.ReadFile(auditPath)
	if err != nil || len(data) == 0 {
		t.Fatalf("expected audit log entry for cleanup, err=%v data=%q", err, data)
	}
}

func TestRemoveOrphan(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.fsType = quota.FSTypeXFS

	dir := filepath.Join(a.nfsBasePath, "to-remove")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	a.orphanLastSeen[dir] = time.Now()

	if err := a.RemoveOrphan(ui.OrphanInfo{Path: dir, DirName: "to-remove"}); err != nil {
		t.Fatalf("RemoveOrphan: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("expected directory to be removed")
	}
	if _, ok := a.orphanLastSeen[dir]; ok {
		t.Fatalf("orphanLastSeen entry should have been cleared")
	}
}

func TestRemoveQuotaForPath(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())

	if err := os.WriteFile(a.projectsFile, []byte("5:/data/x\n6:/data/y\n"), 0644); err != nil {
		t.Fatalf("write projects: %v", err)
	}
	if err := os.WriteFile(a.projidFile, []byte("myproj:5\nother:6\n"), 0644); err != nil {
		t.Fatalf("write projid: %v", err)
	}

	a.removeQuotaForPath("/data/x")

	projects, err := os.ReadFile(a.projectsFile)
	if err != nil {
		t.Fatalf("read projects: %v", err)
	}
	if strings.Contains(string(projects), "5:/data/x") {
		t.Fatalf("expected project entry for /data/x to be removed, got %q", projects)
	}
	if !strings.Contains(string(projects), "6:/data/y") {
		t.Fatalf("unrelated project entry should be preserved, got %q", projects)
	}

	projid, err := os.ReadFile(a.projidFile)
	if err != nil {
		t.Fatalf("read projid: %v", err)
	}
	if strings.Contains(string(projid), "myproj:5") {
		t.Fatalf("expected projid entry for myproj to be removed, got %q", projid)
	}
	if !strings.Contains(string(projid), "other:6") {
		t.Fatalf("unrelated projid entry should be preserved, got %q", projid)
	}

	// Unknown path should be a no-op, not a panic.
	if err := a.removeQuotaForPath("/no/such/path"); err != nil {
		t.Fatalf("unknown path should be a no-op, got error: %v", err)
	}
}

// TestRemoveQuotaForPathFirstMatchWins pins the scan order at the call
// site: with duplicate mapping lines (a corrupted or hand-edited
// /etc/projects or /etc/projid), removeQuotaForPath resolves the FIRST
// line for the path and the FIRST name for that id, as the original
// break-on-match loops did, and leaves the later duplicates alone.
func TestRemoveQuotaForPathFirstMatchWins(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())

	if err := os.WriteFile(a.projectsFile, []byte("5:/data/x\n7:/data/x\n"), 0644); err != nil {
		t.Fatalf("write projects: %v", err)
	}
	if err := os.WriteFile(a.projidFile, []byte("first:5\nsecond:5\nseven:7\n"), 0644); err != nil {
		t.Fatalf("write projid: %v", err)
	}

	if err := a.removeQuotaForPath("/data/x"); err != nil {
		t.Fatalf("removeQuotaForPath: %v", err)
	}

	projects, err := os.ReadFile(a.projectsFile)
	if err != nil {
		t.Fatalf("read projects: %v", err)
	}
	if strings.Contains(string(projects), "5:/data/x") || !strings.Contains(string(projects), "7:/data/x") {
		t.Fatalf("expected only the first matching line (id 5) removed, got %q", projects)
	}

	projid, err := os.ReadFile(a.projidFile)
	if err != nil {
		t.Fatalf("read projid: %v", err)
	}
	if strings.Contains(string(projid), "first:5") || !strings.Contains(string(projid), "second:5") || !strings.Contains(string(projid), "seven:7") {
		t.Fatalf("expected only the first name for id 5 removed, got %q", projid)
	}
}

// TestRemoveQuotaForPathSurfacesRemoveLineFromFileFailure guards the fix for
// the bug flagged on nfs-quota-agent#10: removeQuotaForPath used to discard
// both of its RemoveLineFromFile errors (`_ = quota.RemoveLineFromFile(...)`),
// so a partial metadata cleanup during orphan removal left a stale
// projects/projid entry with nothing in the logs to explain why -- and, since
// PR #56 added the path->id identity check, that stale entry now makes any
// new PV that later claims the same path get permanently rejected.
func TestRemoveQuotaForPathSurfacesRemoveLineFromFileFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: file permission bits are not enforced, so the injected failure would not occur")
	}
	a := newTestAgent(t, fake.NewSimpleClientset())

	if err := os.WriteFile(a.projectsFile, []byte("5:/data/x\n"), 0644); err != nil {
		t.Fatalf("write projects: %v", err)
	}
	if err := os.WriteFile(a.projidFile, []byte("myproj:5\n"), 0644); err != nil {
		t.Fatalf("write projid: %v", err)
	}

	// RemoveLineFromFile rewrites the file in place; making it read-only
	// makes that rewrite fail while the earlier os.ReadFile lookups (which
	// only need read access) still succeed.
	if err := os.Chmod(a.projectsFile, 0444); err != nil {
		t.Fatalf("chmod projects read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(a.projectsFile, 0644) })

	err := a.removeQuotaForPath("/data/x")
	if err == nil {
		t.Fatalf("expected removeQuotaForPath to surface the RemoveLineFromFile failure, got nil")
	}
	if !strings.Contains(err.Error(), a.projectsFile) {
		t.Fatalf("expected error to name the file that failed (%s), got %q", a.projectsFile, err.Error())
	}

	projects, readErr := os.ReadFile(a.projectsFile)
	if readErr != nil {
		t.Fatalf("read projects: %v", readErr)
	}
	if !strings.Contains(string(projects), "5:/data/x") {
		t.Fatalf("failed rewrite should have left the original entry in place, got %q", projects)
	}
}

func TestRemoveOrphanProceedsWhenMetadataCleanupFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: file permission bits are not enforced, so the injected failure would not occur")
	}
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.fsType = quota.FSTypeXFS

	dir := filepath.Join(a.nfsBasePath, "to-remove")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	a.orphanLastSeen[dir] = time.Now()

	if err := os.WriteFile(a.projectsFile, []byte("5:"+dir+"\n"), 0644); err != nil {
		t.Fatalf("write projects: %v", err)
	}
	if err := os.Chmod(a.projectsFile, 0444); err != nil {
		t.Fatalf("chmod projects read-only: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(a.projectsFile, 0644) })

	// A metadata-cleanup failure must not block directory removal: the
	// directory is real and orphaned regardless of whether its stale
	// projects/projid entry could be cleaned up.
	if err := a.RemoveOrphan(ui.OrphanInfo{Path: dir, DirName: "to-remove"}); err != nil {
		t.Fatalf("RemoveOrphan should still succeed when only metadata cleanup fails: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("expected directory to be removed despite the metadata cleanup failure")
	}
}

func TestRunAutoCleanupTicks(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.cleanupDryRun = true
	a.orphanGracePeriod = 0
	a.cleanupInterval = 10 * time.Millisecond

	orphanDir := filepath.Join(a.nfsBasePath, "orphan-tick")
	if err := os.MkdirAll(orphanDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		a.runAutoCleanup(ctx)
		close(done)
	}()

	// Let at least one ticker fire (dry-run, so nothing destructive happens).
	time.Sleep(60 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("runAutoCleanup did not stop after context cancellation")
	}

	if _, err := os.Stat(orphanDir); err != nil {
		t.Fatalf("dry-run auto-cleanup must not remove the directory: %v", err)
	}
}

// TestFindOrphans_APIListFailureFindsNoOrphans guards #11's "Kubernetes API
// 장애... 발생해도 stale state만으로 destructive action을 하지 않는다"
// acceptance item for the orphan-cleanup path specifically: findOrphans
// must treat "the PV list call itself failed" as "I don't know what's
// valid," not as "the API returned zero PVs," which would make every
// directory on disk look orphaned and eligible for deletion. The
// production code already does this correctly (see findOrphans' early
// return on err != nil) -- this test exists so that guarantee is verified
// behavior, not just something true on inspection.
func TestFindOrphans_APIListFailureFindsNoOrphans(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "persistentvolumes", func(action ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("simulated API server outage")
	})

	a := newTestAgent(t, client)
	a.orphanGracePeriod = 0 // would make anything found immediately eligible for deletion

	// A real, existing directory that would be flagged (and, with a zero
	// grace period, immediately deletable) if the list failure were ever
	// mistaken for "no valid paths."
	staleDir := filepath.Join(a.nfsBasePath, "looks-orphaned-but-isnt")
	if err := os.MkdirAll(staleDir, 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	orphans := a.findOrphans(context.Background())
	if len(orphans) != 0 {
		t.Fatalf("findOrphans on a List() failure returned %d orphan(s), want 0 -- a stale/failed API view must never manufacture deletion candidates: %+v", len(orphans), orphans)
	}
	if _, err := os.Stat(staleDir); err != nil {
		t.Fatalf("directory must still exist: %v", err)
	}

	// cleanupOrphans (the actual deletion driver) must be a no-op too, not
	// just findOrphans in isolation.
	a.cleanupOrphans(context.Background())
	if _, err := os.Stat(staleDir); err != nil {
		t.Fatalf("cleanupOrphans must not have deleted anything on a List() failure: %v", err)
	}
}

func newCSIPV(name, share, subDir string) *v1.PersistentVolume {
	attrs := map[string]string{"share": share}
	if subDir != "" {
		attrs["subDir"] = subDir
	}
	return &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{
			CSI: &v1.CSIPersistentVolumeSource{Driver: "nfs.csi.k8s.io", VolumeHandle: name, VolumeAttributes: attrs},
		}},
	}
}

func newPathPV(source v1.PersistentVolumeSource) *v1.PersistentVolume {
	return &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: "p"},
		Spec:       v1.PersistentVolumeSpec{PersistentVolumeSource: source},
	}
}

func mkdirs(t *testing.T, base string, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		if err := os.MkdirAll(filepath.Join(base, dir), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}
}

func TestCleanupOrphansNeverRemovesLivePVData(t *testing.T) {
	released := newBoundPV("pv-released", "/data/ns/released", 1)
	released.Status.Phase = v1.VolumeReleased

	tests := []struct {
		name       string
		serverPath string
		pv         *v1.PersistentVolume
		keep       []string
		remove     []string
	}{
		{name: "directory inside a flat volume", pv: newBoundPV("p", "/data/pv1", 1), keep: []string{"pv1/userdata"}},
		{name: "parent of a deeper volume", pv: newBoundPV("p", "/data/a/b/c", 1), keep: []string{"a/b/c"}},
		{name: "wrong server path", serverPath: "/wrong", pv: newBoundPV("p", "/data/ns/pvc1", 1), keep: []string{"ns/pvc1"}},
		{name: "wrong server path, base below export", serverPath: "/wrong", pv: newBoundPV("p", "/srv/data/ns/pvc1", 1), keep: []string{"data/ns/pvc1", "ns/pvc1"}},
		{name: "server path matching a sibling export", pv: newBoundPV("p", "/data2/ns/pvc1", 1), keep: []string{"ns/pvc1"}},
		{name: "server path too short", serverPath: "/srv", pv: newBoundPV("p", "/srv/nfs/k8s/ns/pvc1", 1), keep: []string{"ns/pvc1"}},
		{name: "dynamic CSI volume", pv: newCSIPV("p", "/data", "ns/pvc1"), keep: []string{"ns/pvc1"}, remove: []string{"ns/dead"}},
		{name: "CSI subDir with placeholders", pv: newCSIPV("p", "/data/team", "${pvc.metadata.namespace}/${pvc.metadata.name}"), keep: []string{"team/ns/pvc1"}, remove: []string{"other/dead"}},
		{name: "CSI share mounted without subDir", pv: newCSIPV("p", "/data/pv1", ""), keep: []string{"pv1/userdata"}},
		{name: "CSI share is the filesystem root", pv: newCSIPV("p", "/", ""), keep: []string{"pv1/userdata", "flat"}},
		{name: "CSI share is the export", pv: newCSIPV("p", "/data", ""), keep: []string{"pv1/userdata", "flat"}},
		{name: "CSI keys in another case", pv: withAttrs(newCSIPV("p", "", ""), map[string]string{"Share": "/data", "SubDir": "ns/pvc1"}), keep: []string{"ns/pvc1"}},
		{name: "provisioner CSI volume without share", pv: withDriver(newCSIPV("p", "", ""), "example.com/nfs"), keep: []string{"ns/pvc1", "flat"}},
		{name: "other driver without share", pv: newCSIPV("p", "", ""), remove: []string{"ns/dead"}},
		{name: "empty server path and root PV", serverPath: "-", pv: newBoundPV("p", "/", 1), keep: []string{"pv1/userdata", "flat"}},
		{name: "CSI subDir inside a flat volume", pv: newCSIPV("p", "/data/pv1", "."), keep: []string{"pv1/userdata"}},
		{name: "released PV", pv: released, keep: []string{"ns/released"}},
		{name: "sibling sharing a name prefix", pv: newBoundPV("p", "/data/pv1", 1), keep: []string{"pv1"}, remove: []string{"pv10"}},
		{name: "orphan beside a live volume", pv: newBoundPV("p", "/data/ns/live", 1), keep: []string{"ns/live"}, remove: []string{"ns/dead"}},
		{name: "local PV on the server's disk", pv: newPathPV(v1.PersistentVolumeSource{Local: &v1.LocalVolumeSource{Path: "/srv/disk/ns/pvc1"}}), keep: []string{"ns/pvc1"}, remove: []string{"ns/dead"}},
		{name: "hostPath PV on the server's disk", pv: newPathPV(v1.PersistentVolumeSource{HostPath: &v1.HostPathVolumeSource{Path: "/srv/disk/ns/pvc1"}}), keep: []string{"ns/pvc1"}, remove: []string{"ns/dead"}},
		{name: "CSI share without a leading slash", pv: newCSIPV("p", "data", ""), keep: []string{"ns/pvc1"}},
		{name: "dot-dot in a native path", pv: newBoundPV("p", "/data/link/../y", 1), keep: []string{"a/y"}},
		{name: "dot-dot in a CSI subDir", pv: newCSIPV("p", "/data", "link/../y"), keep: []string{"a/y"}},
		{name: "volume above the export", serverPath: "/srv/data", pv: newBoundPV("p", "/srv", 1), keep: []string{"ns/pvc1"}},
		{name: "volume at the base path", pv: newBoundPV("p", "/data", 1), keep: []string{"pv1/userdata", "flat", "ns/pvc1"}},
		{name: "empty server path and unclean root PV", serverPath: "-", pv: newBoundPV("p", "//", 1), keep: []string{"pv1/userdata", "flat"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestAgent(t, fake.NewSimpleClientset(tt.pv))
			a.nfsServerPath = "/data"
			switch tt.serverPath {
			case "":
			case "-":
				a.nfsServerPath = ""
			default:
				a.nfsServerPath = tt.serverPath
			}
			a.cleanupDryRun = false
			a.orphanGracePeriod = 0
			mkdirs(t, a.nfsBasePath, tt.keep...)
			mkdirs(t, a.nfsBasePath, tt.remove...)

			a.cleanupOrphans(context.Background())

			for _, dir := range tt.keep {
				if _, err := os.Stat(filepath.Join(a.nfsBasePath, dir)); err != nil {
					t.Errorf("%s must survive cleanup: %v", dir, err)
				}
			}
			for _, dir := range tt.remove {
				if _, err := os.Stat(filepath.Join(a.nfsBasePath, dir)); !os.IsNotExist(err) {
					t.Errorf("%s should have been removed, stat err = %v", dir, err)
				}
			}
		})
	}
}

// A local or hostPath PV names a host path, which can equal the base path while
// --nfs-server-path names an NFSv4 pseudo-root.
func TestCleanupOrphansKeepsLocalPVCoveringBase(t *testing.T) {
	for _, dir := range []func(string) string{filepath.Clean, filepath.Dir} {
		a := newTestAgent(t, fake.NewSimpleClientset())
		path := dir(a.nfsBasePath)
		a.client = fake.NewSimpleClientset(newPathPV(v1.PersistentVolumeSource{Local: &v1.LocalVolumeSource{Path: path}}))
		a.nfsServerPath = "/pseudo"
		a.cleanupDryRun = false
		a.orphanGracePeriod = 0
		mkdirs(t, a.nfsBasePath, "app/userdata")

		a.cleanupOrphans(context.Background())

		if _, err := os.Stat(filepath.Join(a.nfsBasePath, "app/userdata")); err != nil {
			t.Errorf("PV at %s: live data must survive: %v", path, err)
		}
	}
}

// lost+found belongs to the filesystem: e2fsck and xfs_repair put recovered
// files there, so neither it nor its contents may ever be removed.
func TestCleanupOrphansKeepsLostFound(t *testing.T) {
	for _, tc := range []struct {
		name string
		dir  string
	}{
		{"empty", "lost+found"},
		{"with recovered directory", filepath.Join("lost+found", "#123")},
		// A filesystem mounted below the base path has its own, and its
		// mount point must not become a candidate for holding only that.
		{"nested mount", filepath.Join("disk2", "lost+found")},
		{"nested mount with recovered directory", filepath.Join("disk2", "lost+found", "#7")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newTestAgent(t, fake.NewSimpleClientset())
			a.cleanupDryRun = false
			a.orphanGracePeriod = 0
			mkdirs(t, a.nfsBasePath, tc.dir, "orphan")

			a.cleanupOrphans(context.Background())

			if _, err := os.Stat(filepath.Join(a.nfsBasePath, tc.dir)); err != nil {
				t.Fatalf("%s must survive cleanup: %v", tc.dir, err)
			}
			if _, err := os.Stat(filepath.Join(a.nfsBasePath, "orphan")); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("orphan should have been removed, stat err = %v", err)
			}
		})
	}
}

func TestRemoveOrphanRechecksLiveness(t *testing.T) {
	tests := []struct {
		name  string
		after func(t *testing.T, client *fake.Clientset)
	}{
		{name: "PV appears after the scan", after: func(t *testing.T, client *fake.Clientset) {
			pv := newBoundPV("late", "/exports/ns/pvc1", 1)
			if _, err := client.CoreV1().PersistentVolumes().Create(context.Background(), pv, metav1.CreateOptions{}); err != nil {
				t.Fatalf("create PV: %v", err)
			}
		}},
		{name: "PV list fails", after: func(_ *testing.T, client *fake.Clientset) {
			client.PrependReactor("list", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("simulated API server outage")
			})
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			a := newTestAgent(t, client)
			a.fsType = quota.FSTypeXFS
			mkdirs(t, a.nfsBasePath, "ns/pvc1")
			dir := filepath.Join(a.nfsBasePath, "ns", "pvc1")
			projects, projid := "5:"+dir+"\n", "myproj:5\n"
			if err := os.WriteFile(a.projectsFile, []byte(projects), 0o644); err != nil {
				t.Fatalf("write projects: %v", err)
			}
			if err := os.WriteFile(a.projidFile, []byte(projid), 0o644); err != nil {
				t.Fatalf("write projid: %v", err)
			}

			orphans := a.findOrphans(context.Background())
			if len(orphans) != 1 || orphans[0].Path != dir {
				t.Fatalf("unexpected orphans: %+v", orphans)
			}
			tt.after(t, client)

			if err := a.RemoveOrphan(orphans[0]); !errors.Is(err, ErrOrphanProtected) {
				t.Fatalf("expected ErrOrphanProtected, got %v", err)
			}
			if _, err := os.Stat(dir); err != nil {
				t.Errorf("directory must survive: %v", err)
			}
			for file, want := range map[string]string{a.projectsFile: projects, a.projidFile: projid} {
				got, err := os.ReadFile(file)
				if err != nil || string(got) != want {
					t.Errorf("%s = %q (err %v), want %q", file, got, err, want)
				}
			}
		})
	}
}

func TestRemoveOrphanRefusesPathNotInsideBase(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	mkdirs(t, a.nfsBasePath, "keep")
	outside := t.TempDir()

	for _, path := range []string{a.nfsBasePath, a.nfsBasePath + "/", outside, a.nfsBasePath + "/keep/../..", ""} {
		if err := a.RemoveOrphan(ui.OrphanInfo{Path: path}); !errors.Is(err, ErrOrphanProtected) {
			t.Errorf("RemoveOrphan(%q) = %v, want ErrOrphanProtected", path, err)
		}
	}
	for _, dir := range []string{filepath.Join(a.nfsBasePath, "keep"), outside} {
		if _, err := os.Stat(dir); err != nil {
			t.Errorf("%s must survive: %v", dir, err)
		}
	}
}

func TestFindOrphansRestartsGracePeriod(t *testing.T) {
	for _, gone := range []string{"removed", "became live"} {
		t.Run(gone, func(t *testing.T) {
			client := fake.NewSimpleClientset()
			a := newTestAgent(t, client)
			a.orphanGracePeriod = time.Hour
			mkdirs(t, a.nfsBasePath, "ns/pvc1")
			dir := filepath.Join(a.nfsBasePath, "ns", "pvc1")
			a.orphanLastSeen[dir] = time.Now().Add(-2 * time.Hour)

			pvs := client.CoreV1().PersistentVolumes()
			if gone == "removed" {
				if err := os.Remove(dir); err != nil {
					t.Fatalf("remove: %v", err)
				}
			} else if _, err := pvs.Create(context.Background(), newBoundPV("p", "/exports/ns", 1), metav1.CreateOptions{}); err != nil {
				t.Fatalf("create PV: %v", err)
			}
			a.findOrphans(context.Background())

			if gone == "removed" {
				mkdirs(t, a.nfsBasePath, "ns/pvc1")
			} else if err := pvs.Delete(context.Background(), "p", metav1.DeleteOptions{}); err != nil {
				t.Fatalf("delete PV: %v", err)
			}

			orphans := a.findOrphans(context.Background())
			if len(orphans) != 1 || orphans[0].Path != dir || orphans[0].CanDelete {
				t.Fatalf("expected %s with a fresh grace period, got %+v", dir, orphans)
			}
		})
	}
}

func TestFindOrphansKeepsFirstSeenOnFailedScan(t *testing.T) {
	t.Run("PV list fails", func(t *testing.T) {
		client := fake.NewSimpleClientset()
		client.PrependReactor("list", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("simulated API server outage")
		})
		a := newTestAgent(t, client)
		dir := filepath.Join(a.nfsBasePath, "gone")
		a.orphanLastSeen[dir] = time.Now()

		a.findOrphans(context.Background())

		if _, ok := a.orphanLastSeen[dir]; !ok {
			t.Fatalf("first-seen entry dropped after a failed list")
		}
	})

	t.Run("base ReadDir fails", func(t *testing.T) {
		a := newTestAgent(t, fake.NewSimpleClientset())
		a.nfsBasePath = filepath.Join(a.nfsBasePath, "missing")
		dir := filepath.Join(a.nfsBasePath, "gone")
		a.orphanLastSeen[dir] = time.Now()

		a.findOrphans(context.Background())

		if _, ok := a.orphanLastSeen[dir]; !ok {
			t.Fatalf("first-seen entry dropped after a failed base read")
		}
	})

	t.Run("top-level ReadDir fails", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("running as root: file permission bits are not enforced")
		}
		a := newTestAgent(t, fake.NewSimpleClientset())
		mkdirs(t, a.nfsBasePath, "locked/sub")
		locked := filepath.Join(a.nfsBasePath, "locked")
		kept := []string{locked, filepath.Join(locked, "sub")}
		sibling := filepath.Join(a.nfsBasePath, "locked-sibling")
		for _, path := range append([]string{sibling}, kept...) {
			a.orphanLastSeen[path] = time.Now()
		}
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatalf("chmod: %v", err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

		a.findOrphans(context.Background())

		for _, path := range kept {
			if _, ok := a.orphanLastSeen[path]; !ok {
				t.Errorf("first-seen entry for %s dropped although it could not be read", path)
			}
		}
		if _, ok := a.orphanLastSeen[sibling]; ok {
			t.Errorf("first-seen entry for missing %s should have been dropped", sibling)
		}
	})
}

func symlink(t *testing.T, target, link string) {
	t.Helper()
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink %s: %v", link, err)
	}
}

func withAttrs(pv *v1.PersistentVolume, attrs map[string]string) *v1.PersistentVolume {
	pv.Spec.CSI.VolumeAttributes = attrs
	return pv
}

func withDriver(pv *v1.PersistentVolume, driver string) *v1.PersistentVolume {
	pv.Spec.CSI.Driver = driver
	return pv
}

func TestCleanupOrphansFailsClosedOnUnknownLocation(t *testing.T) {
	tests := []struct {
		name   string
		pvPath string
		links  map[string]string // link below base -> target; "BASE/" expands to base
		keep   string
	}{
		{name: "chain of symlinks", pvPath: "/exports/l1", links: map[string]string{"l1": "x/l2", "x/l2": "../y/real"}, keep: "y/real"},
		{name: "dangling symlink to a host path", pvPath: "/exports/link", links: map[string]string{"link": "/no-such-host-dir/ns/real"}, keep: "ns/real"},
		{name: "absolute symlink", pvPath: "/exports/link", links: map[string]string{"link": "BASE/ns/real"}, keep: "ns/real"},
		{name: "symlinked parent", pvPath: "/exports/link/real", links: map[string]string{"link": "ns"}, keep: "ns/real"},
		{name: "symlink loop", pvPath: "/exports/link", links: map[string]string{"link": "link"}, keep: "ns/real"},
		{name: "path that cannot be examined", pvPath: "/exports/" + strings.Repeat("n", 300), keep: "ns/real"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := newTestAgent(t, fake.NewSimpleClientset(newBoundPV("p", tt.pvPath, 1)))
			a.cleanupDryRun = false
			a.orphanGracePeriod = 0
			mkdirs(t, a.nfsBasePath, tt.keep, "flat")
			for link, target := range tt.links {
				if rest, ok := strings.CutPrefix(target, "BASE/"); ok {
					target = filepath.Join(a.nfsBasePath, rest)
				}
				mkdirs(t, a.nfsBasePath, filepath.Dir(link))
				symlink(t, target, filepath.Join(a.nfsBasePath, link))
			}

			if orphans := a.findOrphans(context.Background()); len(orphans) != 0 {
				t.Errorf("nothing may be reported, got %+v", orphans)
			}
			for range 3 {
				a.cleanupOrphans(context.Background())
			}

			for _, dir := range []string{tt.keep, "flat"} {
				if _, err := os.Stat(filepath.Join(a.nfsBasePath, dir)); err != nil {
					t.Errorf("%s must survive: %v", dir, err)
				}
			}
			dir := filepath.Join(a.nfsBasePath, "flat")
			if err := a.RemoveOrphan(ui.OrphanInfo{Path: dir}); !errors.Is(err, ErrOrphanProtected) {
				t.Errorf("RemoveOrphan = %v, want ErrOrphanProtected", err)
			}
		})
	}
}

func TestCleanupOrphansSymlinkedBaseAndFileInPath(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset(
		newBoundPV("p", "/exports/ns/live", 1),
		newBoundPV("q", "/exports/file/sub", 1),
	))
	realBase := a.nfsBasePath
	a.nfsBasePath = filepath.Join(t.TempDir(), "base")
	symlink(t, realBase, a.nfsBasePath)
	mkdirs(t, realBase, "ns/live", "ns/dead")
	if err := os.WriteFile(filepath.Join(realBase, "file"), nil, 0o644); err != nil {
		t.Fatalf("write file: %v", err)
	}
	a.cleanupDryRun = false
	a.orphanGracePeriod = 0

	a.cleanupOrphans(context.Background())

	if _, err := os.Stat(filepath.Join(realBase, "ns", "live")); err != nil {
		t.Errorf("ns/live must survive: %v", err)
	}
	if _, err := os.Stat(filepath.Join(realBase, "ns", "dead")); !os.IsNotExist(err) {
		t.Errorf("ns/dead should have been removed, stat err = %v", err)
	}
}

// swapParent replaces base/ns with a symlink to a directory outside the base
// that holds the same child, and returns that outside child.
func swapParent(t *testing.T, base string) string {
	t.Helper()
	outside := t.TempDir()
	mkdirs(t, outside, "victim/data")
	if err := os.RemoveAll(filepath.Join(base, "ns")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	symlink(t, outside, filepath.Join(base, "ns"))
	return filepath.Join(outside, "victim", "data")
}

func TestRemoveStaysInsideBase(t *testing.T) {
	t.Run("parent swapped before the check", func(t *testing.T) {
		a := newTestAgent(t, fake.NewSimpleClientset())
		mkdirs(t, a.nfsBasePath, "ns/victim")
		data := swapParent(t, a.nfsBasePath)

		err := a.RemoveOrphan(ui.OrphanInfo{Path: filepath.Join(a.nfsBasePath, "ns", "victim")})
		if !errors.Is(err, ErrOrphanProtected) {
			t.Errorf("RemoveOrphan = %v, want ErrOrphanProtected", err)
		}
		if _, err := os.Stat(data); err != nil {
			t.Errorf("outside data must survive: %v", err)
		}
	})

	t.Run("candidate is a symlink", func(t *testing.T) {
		a := newTestAgent(t, fake.NewSimpleClientset())
		link := filepath.Join(a.nfsBasePath, "link")
		symlink(t, t.TempDir(), link)

		if err := a.RemoveOrphan(ui.OrphanInfo{Path: link}); !errors.Is(err, ErrOrphanProtected) {
			t.Errorf("RemoveOrphan = %v, want ErrOrphanProtected", err)
		}
	})

	// Reading a FIFO as the projects file blocks RemoveOrphan between its check
	// and the deletion, which is where the swap has to happen.
	t.Run("parent swapped between check and removal", func(t *testing.T) {
		a := newTestAgent(t, fake.NewSimpleClientset())
		a.fsType = quota.FSTypeXFS
		mkdirs(t, a.nfsBasePath, "ns/victim")
		if err := syscall.Mkfifo(a.projectsFile, 0o644); err != nil {
			t.Fatalf("mkfifo: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			done <- a.RemoveOrphan(ui.OrphanInfo{Path: filepath.Join(a.nfsBasePath, "ns", "victim")})
		}()

		writer, err := os.OpenFile(a.projectsFile, os.O_WRONLY, 0) // returns once the reader is there
		if err != nil {
			t.Fatalf("open fifo: %v", err)
		}
		data := swapParent(t, a.nfsBasePath)
		if err := writer.Close(); err != nil {
			t.Fatalf("close fifo: %v", err)
		}

		if err := <-done; err == nil {
			t.Errorf("expected removal through an escaping symlink to fail")
		}
		if _, err := os.Stat(data); err != nil {
			t.Errorf("outside data must survive: %v", err)
		}
	})

	t.Run("parent swapped after the check", func(t *testing.T) {
		base := t.TempDir()
		mkdirs(t, base, "ns/victim")
		data := swapParent(t, base)

		if err := removeInBase(base, filepath.Join(base, "ns", "victim")); err == nil {
			t.Errorf("expected removal through an escaping symlink to fail")
		}
		if _, err := os.Stat(data); err != nil {
			t.Errorf("outside data must survive: %v", err)
		}
	})
}

// A scan that could not list PVs is an error, also when the request timed out,
// so no caller can read it as "no orphans" or as "every directory is one".
func TestListOrphans_PVListTimeoutIsAnError(t *testing.T) {
	client := fake.NewSimpleClientset()
	client.PrependReactor("list", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, context.DeadlineExceeded
	})
	a := newTestAgent(t, client)
	a.orphanGracePeriod = 0
	dir := filepath.Join(a.nfsBasePath, "live-volume")
	if err := os.MkdirAll(dir, 0o750); err != nil {
		t.Fatal(err)
	}

	orphans, err := a.ListOrphans(context.Background())
	if len(orphans) != 0 || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("ListOrphans = %v, %v", orphans, err)
	}
	if err := a.RemoveOrphan(ui.OrphanInfo{Path: dir, DirName: "live-volume", CanDelete: true}); !errors.Is(err, ErrOrphanProtected) {
		t.Errorf("RemoveOrphan = %v", err)
	}
	if _, err := os.Stat(dir); err != nil {
		t.Fatal(err)
	}
}
