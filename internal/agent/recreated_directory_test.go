package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

const mib = 1 << 20

// snapshotFixture primes the agent while the PV's directory holds existing
// bytes, the way the start-up snapshot sees a directory written while limits
// were not enforced. The PV asks for 1 MiB.
func snapshotFixture(t *testing.T, existing int64) (*QuotaAgent, *v1.PersistentVolume, string) {
	t.Helper()
	base := t.TempDir()
	pv, localPath := brownfieldPV(t, base, "pv-1", mib, existing)
	a := NewQuotaAgent(fake.NewSimpleClientset(pv), base, "/exports", "example.com/nfs")
	a.SetProjectsFile(filepath.Join(base, "projects"))
	a.SetProjidFile(filepath.Join(base, "projid"))
	a.SetStateDir(t.TempDir())
	a.fsType = quota.FSTypeXFS
	writeEmptyProjectMappings(t, a)
	a.primeAppliedQuotasFromDiskOnce()
	return a, pv, localPath
}

// recreate replaces dir with a new directory holding size bytes.
func recreate(t *testing.T, dir string, size int) {
	t.Helper()
	if err := os.RemoveAll(dir); err != nil {
		t.Fatalf("remove: %v", err)
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if size > 0 {
		if err := os.WriteFile(filepath.Join(dir, "data"), make([]byte, size), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
}

func TestRecreatedEmptyDirectoryIsApplied(t *testing.T) {
	withFakeRunner(t, xfsHappyRunner())
	a, pv, localPath := snapshotFixture(t, 2*mib)
	recreate(t, localPath, 0)

	if err := a.ensureQuota(context.Background(), pv, 0); err != nil {
		t.Fatalf("ensureQuota on a recreated empty directory: %v", err)
	}
	if got := a.appliedQuotas[localPath].enforcedBytes; got != mib {
		t.Fatalf("enforced = %d, want %d", got, mib)
	}
}

// A directory still holding more than the limit is refused with the reason
// unchanged, and the refusal names what was measured, not the snapshot.
func TestRecreatedDirectoryLargerThanLimitIsRefused(t *testing.T) {
	withFakeRunner(t, xfsHappyRunner())
	a, pv, localPath := snapshotFixture(t, 4*mib)
	recreate(t, localPath, 2*mib)

	err := a.ensureQuota(context.Background(), pv, 0)
	wantRefused(t, a, pv, localPath, err, "holds 2.0 MiB")
}

func TestRecreatedDirectoryBelowLimitIsApplied(t *testing.T) {
	for name, size := range map[string]int{"half": mib / 2, "exactly the limit": mib} {
		t.Run(name, func(t *testing.T) {
			withFakeRunner(t, xfsHappyRunner())
			a, pv, localPath := snapshotFixture(t, 2*mib)
			recreate(t, localPath, size)
			if err := a.ensureQuota(context.Background(), pv, 0); err != nil {
				t.Fatalf("ensureQuota: %v", err)
			}
			if _, ok := a.priorUsageFromDisk[localPath]; ok {
				t.Fatal("stale snapshot entry kept after the limit is in force")
			}
		})
	}
}

// A directory that cannot be measured completely is refused.
func TestMeasurementFailureIsRefused(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"unreadable subdirectory": func(t *testing.T, dir string) {
			if os.Geteuid() == 0 {
				t.Skip("root reads any directory")
			}
			recreate(t, dir, 0)
			sub := filepath.Join(dir, "locked")
			if err := os.Mkdir(sub, 0); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })
		},
		// The walk would not follow the link and would find nothing.
		"path replaced by a symbolic link": func(t *testing.T, dir string) {
			moved := filepath.Join(t.TempDir(), "moved")
			if err := os.Rename(dir, moved); err != nil {
				t.Fatalf("rename: %v", err)
			}
			if err := os.Symlink(moved, dir); err != nil {
				t.Fatalf("symlink: %v", err)
			}
		},
	}
	for name, damage := range cases {
		t.Run(name, func(t *testing.T) {
			withFakeRunner(t, xfsHappyRunner())
			a, pv, localPath := snapshotFixture(t, 2*mib)
			damage(t, localPath)
			err := a.ensureQuota(context.Background(), pv, 0)
			wantRefused(t, a, pv, localPath, err, "measuring")
		})
	}
}

// A refused directory is not walked again within remeasureInterval, is walked
// again after it, and a larger limit is measured at once.
func TestRefusedDirectoryIsRemeasuredAfterInterval(t *testing.T) {
	withFakeRunner(t, xfsHappyRunner())
	a, pv, localPath := snapshotFixture(t, 4*mib)
	ctx := context.Background()

	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "holds 4.0 MiB")
	recreate(t, localPath, 0)
	// Not walked: the answer is still the earlier one.
	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "holds 4.0 MiB")

	last := a.usageRefusals[localPath]
	last.at = last.at.Add(-remeasureInterval)
	a.usageRefusals[localPath] = last
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("after the interval: %v", err)
	}
}

func TestLargerLimitIsMeasuredAtOnce(t *testing.T) {
	withFakeRunner(t, xfsHappyRunner())
	a, pv, localPath := snapshotFixture(t, 8*mib)
	ctx := context.Background()

	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "holds 8.0 MiB")
	recreate(t, localPath, 2*mib)
	if err := a.ensureQuota(ctx, pv, 16*mib); err != nil {
		t.Fatalf("limit above the last measurement: %v", err)
	}
}

func TestRefusedMeasurementIsPrunedWithItsPV(t *testing.T) {
	withFakeRunner(t, xfsHappyRunner())
	a, pv, localPath := snapshotFixture(t, 2*mib)
	wantRefused(t, a, pv, localPath, a.ensureQuota(context.Background(), pv, 0), "holds 2.0 MiB")

	a.pruneAppliedQuotas(map[string]struct{}{}, map[string]struct{}{})
	if len(a.usageRefusals) != 0 {
		t.Fatalf("usageRefusals = %v, want empty", a.usageRefusals)
	}
}

// A failed apply keeps the snapshot entry, so data written meanwhile is
// measured on the next attempt.
func TestFailedApplyAfterMeasurementMeasuresAgain(t *testing.T) {
	runner := xfsHappyRunner()
	happy := runner.fn
	var failLimit atomic.Bool
	failLimit.Store(true)
	runner.fn = func(name string, args ...string) ([]byte, error) {
		if failLimit.Load() && len(args) >= 3 && strings.HasPrefix(args[2], "limit ") {
			return nil, errors.New("simulated limit failure")
		}
		return happy(name, args...)
	}
	withFakeRunner(t, runner)
	a, pv, localPath := snapshotFixture(t, 2*mib)
	recreate(t, localPath, 0)
	ctx := context.Background()

	if err := a.ensureQuota(ctx, pv, 0); err == nil {
		t.Fatal("expected the limit command failure")
	}
	failLimit.Store(false)
	recreate(t, localPath, 2*mib)
	// The failed apply left the project mapping behind but the stubbed report
	// has no row for it, so the directory is measured again.
	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "holds 2.0 MiB")
}

// The watch path and the periodic sync may both be measuring the same PV.
func TestConcurrentEnsureQuotaOnMeasuredPath(t *testing.T) {
	runner := xfsHappyRunner()
	withFakeRunner(t, runner)
	a, pv, localPath := snapshotFixture(t, 2*mib)
	recreate(t, localPath, 0)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := a.ensureQuota(context.Background(), pv, 0); err != nil {
				t.Errorf("ensureQuota: %v", err)
			}
		}()
	}
	wg.Wait()

	if got := a.appliedQuotas[localPath].enforcedBytes; got != mib {
		t.Fatalf("enforced = %d, want %d", got, mib)
	}
	limits := 0
	for _, c := range runner.callsSnapshot() {
		if len(c.args) >= 3 && strings.HasPrefix(c.args[2], "limit ") {
			limits++
		}
	}
	if limits != 1 {
		t.Fatalf("limit commands = %d, want 1", limits)
	}
}

// btrfs: a recreated directory the qgroup report has no row for is measured
// the same way.
func TestBtrfsRecreatedDirectoryWithoutQgroupRowIsMeasured(t *testing.T) {
	runner := &fakeRunner{fn: func(string, ...string) ([]byte, error) { return nil, nil }}
	withFakeRunner(t, runner)
	a, pv, localPath := snapshotFixture(t, 0)
	a.fsType = quota.FSTypeBtrfs
	a.priorUsageFromDisk[localPath] = 2 * mib
	recreate(t, localPath, 2*mib)
	err := a.ensureQuota(context.Background(), pv, 0)
	wantRefused(t, a, pv, localPath, err, "holds 2.0 MiB")
}

// A path the report has a row for is decided by the row, not by a walk: the
// directory here is empty and the report says it holds 4 MiB.
func TestPathWithReportRowIsNotWalked(t *testing.T) {
	runner := &fakeRunner{fn: func(string, ...string) ([]byte, error) {
		return []byte("#7     4096      0      0    00 [------]\n"), nil
	}}
	withFakeRunner(t, runner)
	a, pv, localPath := snapshotFixture(t, 0)
	if err := os.WriteFile(a.projectsFile, []byte("7:"+localPath+"\n"), 0o644); err != nil {
		t.Fatalf("write projects: %v", err)
	}
	a.priorUsageFromDisk[localPath] = 2 * mib
	err := a.ensureQuota(context.Background(), pv, 0)
	wantRefused(t, a, pv, localPath, err, "below current usage 4.0 MiB")
}

// A report that cannot be read says nothing about whether the path has a
// project: still refused, even though the directory is empty (#90(b)).
func TestUnreadableReportIsRefusedWithoutWalking(t *testing.T) {
	runner := &fakeRunner{}
	withFakeRunner(t, runner)
	a, pv, localPath := snapshotFixture(t, 2*mib)
	recreate(t, localPath, 0)
	runner.fn = func(string, ...string) ([]byte, error) { return nil, errors.New("simulated report failure") }

	err := a.ensureQuota(context.Background(), pv, 0)
	wantRefused(t, a, pv, localPath, err, "startup snapshot recorded 2.0 MiB")
}

func wantRefused(t *testing.T, a *QuotaAgent, pv *v1.PersistentVolume, localPath string, err error, message string) {
	t.Helper()
	if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), message) {
		t.Fatalf("err = %v, want errUnsafeShrink mentioning %q", err, message)
	}
	if _, ok := a.appliedQuotas[localPath]; ok {
		t.Fatal("a refused apply left an applied-quota entry")
	}
	got, getErr := a.client.CoreV1().PersistentVolumes().Get(context.Background(), pv.Name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("get pv: %v", getErr)
	}
	if got.Annotations[AnnotationQuotaStatusReason] != v1alpha1.ReasonUnsafeShrinkRejected {
		t.Fatalf("reason = %q, want %q", got.Annotations[AnnotationQuotaStatusReason], v1alpha1.ReasonUnsafeShrinkRejected)
	}
}
