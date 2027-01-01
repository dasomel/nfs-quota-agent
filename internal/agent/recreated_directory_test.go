package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

const mib = 1 << 20

// snapshotFixture primes the agent, running on runner, while the PV's directory
// holds existing bytes under a limit the start-up snapshot does not see
// (underLimits). The PV asks for 1 MiB.
func snapshotFixture(t *testing.T, runner *fakeRunner, existing int64) (*QuotaAgent, *v1.PersistentVolume, string) {
	t.Helper()
	withFakeRunner(t, runner)
	base := t.TempDir()
	pv, localPath := brownfieldPV(t, base, "pv-1", mib, existing)
	a := NewQuotaAgent(fake.NewSimpleClientset(pv), base, "/exports", "example.com/nfs")
	a.SetProjectsFile(filepath.Join(base, "projects"))
	a.SetProjidFile(filepath.Join(base, "projid"))
	a.SetStateDir(t.TempDir())
	a.fsType = quota.FSTypeXFS
	writeEmptyProjectMappings(t, a)
	underLimits(t, a, runner, pv)
	a.primeAppliedQuotasFromDiskOnce()
	return a, pv, localPath
}

// underLimits stands in for a kernel that holds a hard limit for each PV's
// project ID, carried by the directory at its path, with no mapping line for
// it: the start-up snapshot does not see the limit. Only a directory under a
// limit is measured or refused for its data (D52, D54). Another directory made
// at the path carries what the projects file gives it. A report of one of these
// IDs shows the limit until the agent sets its own.
func underLimits(t *testing.T, a *QuotaAgent, runner *fakeRunner, pvs ...*v1.PersistentVolume) {
	t.Helper()
	type held struct {
		dir os.FileInfo
		id  uint32
	}
	dirs := make(map[string]held)
	ids := make(map[string]bool)
	for _, pv := range pvs {
		path := a.nfsPathToLocal(a.getNFSPath(pv))
		dir, err := os.Lstat(path)
		if err != nil {
			t.Fatal(err)
		}
		id := a.hashProjectName(a.getProjectName(pv))
		dirs[path], ids[strconv.FormatUint(uint64(id), 10)] = held{dir, id}, true
	}
	t.Cleanup(quota.SetProjectIDReaderForTesting(func(path string) (uint32, error) {
		now, err := os.Lstat(path)
		if err != nil {
			return 0, err
		}
		if !now.IsDir() {
			return 0, fmt.Errorf("%s is not a directory", path)
		}
		if h, ok := dirs[path]; ok && os.SameFile(h.dir, now) {
			return h.id, nil
		}
		return mappedTag(a, path)
	}))
	inner := runner.fn
	runner.fn = func(name string, args ...string) ([]byte, error) {
		out, err := inner(name, args...)
		if name != "xfs_quota" || len(args) < 3 || err != nil {
			return out, err
		}
		if fields := strings.Fields(args[2]); len(fields) > 1 && fields[0] == "report" && fields[len(fields)-2] == "-U" {
			id := fields[len(fields)-1]
			if ids[id] && !strings.Contains(string(out), "#"+id+" ") {
				out = fmt.Appendf(out, "#%s 0 0 %d 00 [------]\n", id, 64*mib>>10)
			}
		}
		return out, err
	}
}

// recreate replaces dir with a new directory holding size bytes. The old one
// is moved aside, not removed, so the new one cannot get its inode number.
func recreate(t *testing.T, dir string, size int) {
	t.Helper()
	if err := os.Rename(dir, filepath.Join(t.TempDir(), "old")); err != nil {
		t.Fatalf("move aside: %v", err)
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

// refill replaces what dir holds with size bytes; the directory keeps the
// unseen limit set up by underLimits.
func refill(t *testing.T, dir string, size int) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	for _, entry := range entries {
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			t.Fatalf("remove: %v", err)
		}
	}
	if size > 0 {
		if err := os.WriteFile(filepath.Join(dir, "data"), make([]byte, size), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
}

func TestRecreatedEmptyDirectoryIsApplied(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 2*mib)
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
func TestDirectorySeenAtStartStillLargerThanLimitIsRefused(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 4*mib)
	refill(t, localPath, 2*mib)

	err := a.ensureQuota(context.Background(), pv, 0)
	wantRefused(t, a, pv, localPath, err, "holds 2.0 MiB")
}

// Another directory than the one under a limit, carrying none, gets the
// limit whatever it holds: a refusal would leave it without one (D52, D54).
func TestRecreatedDirectoryLargerThanLimitIsApplied(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 4*mib)
	recreate(t, localPath, 2*mib)

	if err := a.ensureQuota(context.Background(), pv, 0); err != nil {
		t.Fatalf("ensureQuota: %v", err)
	}
	if got := a.appliedQuotas[localPath].enforcedBytes; got != mib {
		t.Fatalf("enforced = %d, want %d", got, mib)
	}
}

func TestDirectoryNowBelowLimitIsApplied(t *testing.T) {
	for name, size := range map[string]int{"half": mib / 2, "exactly the limit": mib} {
		t.Run(name, func(t *testing.T) {
			a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 2*mib)
			refill(t, localPath, size)
			if err := a.ensureQuota(context.Background(), pv, 0); err != nil {
				t.Fatalf("ensureQuota: %v", err)
			}
			if got := a.priorUsageFromDisk[localPath]; got > uint64(mib) || (got == 0) != (size == 0) {
				t.Fatalf("snapshot entry = %d after measuring %d bytes", got, size)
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
			refill(t, dir, 0)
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
			a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 2*mib)
			damage(t, localPath)
			err := a.ensureQuota(context.Background(), pv, 0)
			// A link never reaches the measurement: the path itself is refused.
			if isLink(t, localPath) {
				wantUnsafePath(t, a, pv, localPath, err)
				return
			}
			wantRefused(t, a, pv, localPath, err, "measuring")
		})
	}
}

// stoppedClock makes the agent's measurement time move only when the test
// says so.
func stoppedClock(a *QuotaAgent) (advance func(time.Duration)) {
	var mu sync.Mutex
	now := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	a.usageClock = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	return func(d time.Duration) {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(d)
	}
}

// nestedData moves the fixture's data one level down, where removing it leaves
// the top directory's modification time alone.
func nestedData(t *testing.T, dir string) (file string) {
	t.Helper()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	file = filepath.Join(sub, "data")
	if err := os.Rename(filepath.Join(dir, "existing-data.bin"), file); err != nil {
		t.Fatalf("rename: %v", err)
	}
	ageDir(t, dir)
	return file
}

// An unchanged directory is not walked again before the interval, and only the
// interval notices a removal deeper in the tree.
func TestDeepDeletionIsSeenAfterTheInterval(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 4*mib)
	advance := stoppedClock(a)
	file := nestedData(t, localPath)
	ctx := context.Background()

	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "holds 4.0 MiB (measured at 2030-01-02T03:04:05Z, 0s ago)")
	if err := os.Remove(file); err != nil {
		t.Fatalf("remove: %v", err)
	}
	advance(remeasureFloor - time.Second)
	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "holds 4.0 MiB (measured at 2030-01-02T03:04:05Z, 29s ago)")

	advance(time.Second)
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("after the interval: %v", err)
	}
}

func TestRemeasureIntervalFollowsWalkDuration(t *testing.T) {
	dir := t.TempDir()
	info, err := os.Lstat(dir)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	at := time.Now()
	for _, c := range []struct{ took, want time.Duration }{
		{time.Millisecond, 30 * time.Second},
		{3 * time.Second, 30 * time.Second},
		{12 * time.Second, 2 * time.Minute},
		{time.Minute, 5 * time.Minute},
	} {
		m := usageMeasurement{at: at, took: c.took, uid: "u", dir: info}
		if !m.reusable("u", dir, at.Add(c.want-time.Nanosecond)) {
			t.Errorf("walk of %s: walked again before %s", c.took, c.want)
		}
		if m.reusable("u", dir, at.Add(c.want)) {
			t.Errorf("walk of %s: not walked again at %s", c.took, c.want)
		}
		if m.reusable("other", dir, at) {
			t.Errorf("walk of %s: reused for another PV object", c.took)
		}
	}
}

// Only another directory ends the reuse before the interval.
func TestAnotherDirectoryIsMeasuredAtOnce(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 4*mib)
	stoppedClock(a)
	pv.UID = "same"
	ctx := context.Background()
	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "holds 4.0 MiB")
	recreate(t, localPath, 0)
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("ensureQuota on another directory: %v", err)
	}
}

// Changing the volume's top level, which its tenant can do at will, does not
// buy a walk before the interval.
func TestModifiedDirectoryIsNotMeasuredBeforeTheInterval(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 4*mib)
	advance := stoppedClock(a)
	walks := countWalks(a)
	ageDir(t, localPath)
	ctx := context.Background()
	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "holds 4.0 MiB")

	if err := os.Remove(filepath.Join(localPath, "existing-data.bin")); err != nil {
		t.Fatalf("remove: %v", err)
	}
	advance(remeasureFloor - time.Second)
	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "holds 4.0 MiB")
	if got := walks.Load(); got != 1 {
		t.Fatalf("walks = %d, want 1", got)
	}
	advance(time.Second)
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("after the interval: %v", err)
	}
}

// A new PV object is measured even though the directory looks the same.
func TestNewPVIsMeasuredAtOnce(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 4*mib)
	stoppedClock(a)
	pv.UID = "first"
	file := nestedData(t, localPath)
	ctx := context.Background()
	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "holds 4.0 MiB")
	if err := os.Remove(file); err != nil {
		t.Fatalf("remove: %v", err)
	}
	pv.UID = "second"
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("new PV object: %v", err)
	}
}

func TestWalkPastDeadlineIsRefused(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 2*mib)
	refill(t, localPath, 0)
	a.usageWalkTimeout = -time.Second // already past

	err := a.ensureQuota(context.Background(), pv, 0)
	wantRefused(t, a, pv, localPath, err, "measuring")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
}

// expiringContext reports its deadline as exceeded from the given check on.
type expiringContext struct {
	context.Context
	left, checks int
}

func (c *expiringContext) Err() error {
	c.checks++
	if c.checks > c.left {
		return context.DeadlineExceeded
	}
	return nil
}

// The walk runs on the calling goroutine and visits nothing more once the
// context is done.
func TestWalkStopsWhenContextIsDone(t *testing.T) {
	dir := t.TempDir()
	for i := range 50 {
		if err := os.WriteFile(filepath.Join(dir, strconv.Itoa(i)), []byte("x"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	ctx := &expiringContext{Context: context.Background(), left: 5}
	used, err := walkUsage(ctx, dir)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("walkUsage = %d, %v, want context.DeadlineExceeded", used, err)
	}
	if ctx.checks != 6 {
		t.Fatalf("context checked %d times, want the walk to end at the 6th", ctx.checks)
	}
}

// The watch path and the periodic sync over a refused directory, then over one
// that changed under them.
func TestConcurrentWatchAndSyncOnMeasuredPath(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 4*mib)
	a.processAllNFS = true // the sync must take this PV too
	ageDir(t, localPath)
	ctx := context.Background()
	both := func() {
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(2)
			go func() {
				defer wg.Done()
				_ = a.ensureQuota(ctx, pv, 0)
			}()
			go func() {
				defer wg.Done()
				if err := a.syncAllQuotas(ctx); err != nil {
					t.Errorf("syncAllQuotas: %v", err)
				}
			}()
		}
		wg.Wait()
	}

	both()
	if _, ok := a.appliedQuotas[localPath]; ok {
		t.Fatal("applied over a directory larger than the limit")
	}
	recreate(t, localPath, 0)
	both()
	if got := a.appliedQuotas[localPath].enforcedBytes; got != mib {
		t.Fatalf("enforced = %d, want %d", got, mib)
	}
}

func TestLargerLimitIsMeasuredAtOnce(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 8*mib)
	ctx := context.Background()

	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "holds 8.0 MiB")
	recreate(t, localPath, 2*mib)
	if err := a.ensureQuota(ctx, pv, 16*mib); err != nil {
		t.Fatalf("limit above the last measurement: %v", err)
	}
}

func TestRefusedMeasurementIsPrunedWithItsPV(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 2*mib)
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
	a, pv, localPath := snapshotFixture(t, runner, 2*mib)
	refill(t, localPath, 0)
	ctx := context.Background()

	if err := a.ensureQuota(ctx, pv, 0); err == nil {
		t.Fatal("expected the limit command failure")
	}
	failLimit.Store(false)
	refill(t, localPath, 2*mib)
	// The failed apply left the project mapping behind but the stubbed report
	// has no row for it, so the directory is measured again.
	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "holds 2.0 MiB")
}

// The watch path and the periodic sync may both be measuring the same PV.
func TestConcurrentEnsureQuotaOnMeasuredPath(t *testing.T) {
	runner := xfsHappyRunner()
	a, pv, localPath := snapshotFixture(t, runner, 2*mib)
	refill(t, localPath, 0)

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
	a, pv, localPath := snapshotFixture(t, runner, 0)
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
	a, pv, localPath := snapshotFixture(t, runner, 0)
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
	runner := xfsHappyRunner()
	a, pv, localPath := snapshotFixture(t, runner, 2*mib)
	recreate(t, localPath, 0)
	runner.fn = func(string, ...string) ([]byte, error) { return nil, errors.New("simulated report failure") }

	err := a.ensureQuota(context.Background(), pv, 0)
	wantRefused(t, a, pv, localPath, err, "last recorded usage (start-up snapshot) is 2.0 MiB")
}

func isLink(t *testing.T, path string) bool {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatalf("lstat: %v", err)
	}
	return info.Mode()&os.ModeSymlink != 0
}

func wantUnsafePath(t *testing.T, a *QuotaAgent, pv *v1.PersistentVolume, localPath string, err error) {
	t.Helper()
	if !errors.Is(err, errUnsafePath) {
		t.Fatalf("err = %v, want errUnsafePath", err)
	}
	if _, ok := a.appliedQuotas[localPath]; ok {
		t.Fatal("a refused apply left an applied-quota entry")
	}
	got, getErr := a.client.CoreV1().PersistentVolumes().Get(context.Background(), pv.Name, metav1.GetOptions{})
	if getErr != nil {
		t.Fatalf("get pv: %v", getErr)
	}
	if got.Annotations[AnnotationQuotaStatusReason] != v1alpha1.ReasonUnsafePath {
		t.Fatalf("reason = %q, want %q", got.Annotations[AnnotationQuotaStatusReason], v1alpha1.ReasonUnsafePath)
	}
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

// ageDir moves dir's modification time into the past, so that a later change
// moves it whatever the filesystem's timestamp granularity is.
func ageDir(t *testing.T, dir string) {
	t.Helper()
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(dir, old, old); err != nil {
		t.Fatalf("chtimes: %v", err)
	}
}

// The operator's sequence: refused, PV deleted, directory removed and created
// again, the same name applied again at once.
func TestRecreatedDirectoryWithNewPVIsAppliedAtOnce(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 4*mib)
	pv.UID = "first"
	ageDir(t, localPath)
	wantRefused(t, a, pv, localPath, a.ensureQuota(context.Background(), pv, 0), "holds 4.0 MiB")

	recreate(t, localPath, 0)
	pv.UID = "second"
	if err := a.ensureQuota(context.Background(), pv, 0); err != nil {
		t.Fatalf("new PV on a recreated directory: %v", err)
	}
}

// A refusal served from the earlier measurement says when it was taken.
func TestCachedRefusalNamesMeasurementTime(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 4*mib)
	ctx := context.Background()

	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "holds 4.0 MiB")
	wantRefused(t, a, pv, localPath, a.ensureQuota(ctx, pv, 0), "measured at ")
}

// countWalks counts the directory walks a makes.
func countWalks(a *QuotaAgent) *atomic.Int32 {
	var n atomic.Int32
	a.usageWalk = func(ctx context.Context, path string) (uint64, error) {
		n.Add(1)
		return walkUsage(ctx, path)
	}
	return &n
}

// deletePVAndMapping is what deleting a PV and cleaning up after it leaves: no
// cache entry and no report row.
func deletePVAndMapping(t *testing.T, a *QuotaAgent, pv *v1.PersistentVolume) {
	t.Helper()
	a.forgetAppliedQuotaForPV(pv)
	writeEmptyProjectMappings(t, a)
}

func withCapacity(pv *v1.PersistentVolume, uid string, size int64) *v1.PersistentVolume {
	next := pv.DeepCopy()
	next.UID = types.UID(uid)
	next.Annotations = nil
	next.Spec.Capacity = v1.ResourceList{v1.ResourceStorage: *resource.NewQuantity(size, resource.DecimalSI)}
	return next
}

// What an approval measured stays as evidence against a later, smaller request.
func TestMeasuredUsageStillGuardsAfterApply(t *testing.T) {
	runner := xfsHappyRunner()
	a, pv, localPath := snapshotFixture(t, runner, 2*mib)
	keptTags(t, a, runner) // the first limit stays in force
	refill(t, localPath, 900<<10)
	ctx := context.Background()
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	deletePVAndMapping(t, a, pv)

	next := withCapacity(pv, "second", 512<<10)
	wantRefused(t, a, next, localPath, a.ensureQuota(ctx, next, 0), "holds 900.0 KiB")
}

func TestEmptyMeasurementAllowsLaterSmallerLimit(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 2*mib)
	refill(t, localPath, 0)
	ctx := context.Background()
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	deletePVAndMapping(t, a, pv)

	if err := a.ensureQuota(ctx, withCapacity(pv, "second", 512<<10), 0); err != nil {
		t.Fatalf("smaller limit on an empty directory: %v", err)
	}
}

// An approval holds only for the directory that was measured.
func TestSwappedDirectoryIsNotApproved(t *testing.T) {
	// Both the original directory and the one swapped in are under a limit, so
	// the measurement is made and the swap is not accepted without another (D52, D54).
	const itsID = 4242
	fixture := func(t *testing.T) (*QuotaAgent, *v1.PersistentVolume, string) {
		runner := xfsHappyRunner()
		happy := runner.fn
		runner.fn = func(name string, args ...string) ([]byte, error) {
			if len(args) >= 3 && strings.HasSuffix(args[2], fmt.Sprintf(" -U %d", itsID)) {
				return fmt.Appendf(nil, "#%d 4096 0 8192 00 [------]\n", itsID), nil
			}
			return happy(name, args...)
		}
		a, pv, localPath := snapshotFixture(t, runner, 2*mib)
		t.Cleanup(quota.SetProjectIDReaderForTesting(func(path string) (uint32, error) {
			if _, err := os.Lstat(path); err != nil {
				return 0, err
			}
			return itsID, nil
		}))
		return a, pv, localPath
	}
	toOther := func(t *testing.T, dir string) { recreate(t, dir, 4*mib) }
	toSymlink := func(t *testing.T, dir string) {
		moved := filepath.Join(t.TempDir(), "moved")
		if err := os.Rename(dir, moved); err != nil {
			t.Errorf("rename: %v", err)
		}
		if err := os.Symlink(moved, dir); err != nil {
			t.Errorf("symlink: %v", err)
		}
	}
	for swapName, swap := range map[string]func(*testing.T, string){"directory": toOther, "symbolic link": toSymlink} {
		t.Run("during the walk, "+swapName, func(t *testing.T) {
			a, pv, localPath := fixture(t)
			refill(t, localPath, 0)
			a.usageWalk = func(ctx context.Context, path string) (uint64, error) {
				used, err := walkUsage(ctx, path)
				swap(t, path)
				return used, err
			}
			err := a.ensureQuota(context.Background(), pv, 0)
			if isLink(t, localPath) {
				wantUnsafePath(t, a, pv, localPath, err)
				return
			}
			wantRefused(t, a, pv, localPath, err, "measuring")
		})
		t.Run("after the measurement, "+swapName, func(t *testing.T) {
			a, pv, localPath := fixture(t)
			refill(t, localPath, 0)
			// The second clock read stamps a finished measurement.
			var reads atomic.Int32
			a.usageClock = func() time.Time {
				if reads.Add(1) == 2 {
					swap(t, localPath)
				}
				return time.Unix(0, 0)
			}
			err := a.ensureQuota(context.Background(), pv, 0)
			if isLink(t, localPath) {
				wantUnsafePath(t, a, pv, localPath, err)
				return
			}
			wantRefused(t, a, pv, localPath, err, "measuring")
		})
	}
}

func TestWalkOfNonDirectoryIsAnError(t *testing.T) {
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(t.TempDir(), link); err != nil {
		t.Fatalf("symlink: %v", err)
	}
	for _, path := range []string{link, filepath.Join(t.TempDir(), "gone")} {
		if used, err := walkUsage(context.Background(), path); err == nil {
			t.Errorf("walkUsage(%s) = %d, nil, want an error", path, used)
		}
	}
}

func TestHardLinksAreCountedOnce(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 2*mib)
	refill(t, localPath, 600<<10)
	if err := os.Link(filepath.Join(localPath, "data"), filepath.Join(localPath, "again")); err != nil {
		t.Fatalf("link: %v", err)
	}
	if err := a.ensureQuota(context.Background(), pv, 0); err != nil {
		t.Fatalf("600 KiB linked twice against 1 MiB: %v", err)
	}
}

func TestCancelledWalkIsNotARefusal(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 2*mib)
	auditPath := filepath.Join(t.TempDir(), "audit.log")
	logger, err := audit.NewLogger(audit.Config{Enabled: true, FilePath: auditPath, NodeName: "n", AgentID: "a"})
	if err != nil {
		t.Fatalf("audit logger: %v", err)
	}
	a.SetAuditLogger(logger)
	ctx, cancel := context.WithCancel(context.Background())
	a.usageWalk = func(walkCtx context.Context, _ string) (uint64, error) {
		cancel()
		select {
		case <-walkCtx.Done():
			return 0, walkCtx.Err()
		case <-time.After(5 * time.Second):
			t.Error("the walk was not stopped by the caller's cancellation")
			return 4 * mib, nil
		}
	}

	err = a.ensureQuota(ctx, pv, 0)
	if !errors.Is(err, context.Canceled) || errors.Is(err, errUnsafeShrink) {
		t.Fatalf("err = %v, want only context.Canceled", err)
	}
	if len(a.usageRefusals) != 0 {
		t.Errorf("cached: %v", a.usageRefusals)
	}
	got, err := a.client.CoreV1().PersistentVolumes().Get(context.Background(), pv.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	if len(got.Annotations) != 0 {
		t.Errorf("PV status written: %v", got.Annotations)
	}
	if data, _ := os.ReadFile(auditPath); len(data) != 0 {
		t.Errorf("audited: %s", data)
	}
	if _, ok := a.appliedQuotas[localPath]; ok {
		t.Error("applied after cancellation")
	}
}

// A walk never gets so long that it alone makes liveness fail.
func TestWalkDeadlineFollowsSyncInterval(t *testing.T) {
	for _, c := range []struct{ interval, want time.Duration }{
		{5 * time.Second, 10 * time.Second},
		{30 * time.Second, time.Minute},
		{time.Hour, time.Minute},
	} {
		t.Run(c.interval.String(), func(t *testing.T) {
			a, pv, _ := snapshotFixture(t, xfsHappyRunner(), 2*mib)
			a.SetSyncInterval(c.interval)
			var left time.Duration
			a.usageWalk = func(ctx context.Context, _ string) (uint64, error) {
				if deadline, ok := ctx.Deadline(); ok {
					left = time.Until(deadline)
				}
				return 0, nil
			}
			if err := a.ensureQuota(context.Background(), pv, 0); err != nil {
				t.Fatalf("ensureQuota: %v", err)
			}
			if left > c.want || left < c.want-time.Second {
				t.Fatalf("walk deadline in %s, want %s", left, c.want)
			}
		})
	}
}

// The walk runs without mu: another volume is served meanwhile.
func TestWalkDoesNotBlockOtherVolumes(t *testing.T) {
	a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 2*mib)
	other, _ := brownfieldPV(t, filepath.Dir(localPath), "pv-2", mib, 0)
	entered, release := make(chan struct{}), make(chan struct{})
	a.usageWalk = func(context.Context, string) (uint64, error) {
		close(entered)
		<-release
		return 0, nil
	}
	first := make(chan error, 1)
	go func() { first <- a.ensureQuota(context.Background(), pv, 0) }()
	<-entered

	second := make(chan error, 1)
	go func() { second <- a.ensureQuota(context.Background(), other, 0) }()
	select {
	case err := <-second:
		if err != nil {
			t.Errorf("other volume: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Error("another volume waited for the walk")
	}
	close(release)
	if err := <-first; err != nil {
		t.Errorf("measured volume: %v", err)
	}
}

// The limit is compared as the filesystem enforces it, floored to whole KB.
func TestMeasuredUsageIsComparedWithEnforcedValue(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		t.Run(fsType, func(t *testing.T) {
			a, pv, localPath := snapshotFixture(t, xfsHappyRunner(), 2*mib)
			a.fsType = fsType
			a.usageWalk = func(context.Context, string) (uint64, error) { return mib + 500, nil }
			pv = withCapacity(pv, "u", mib+1000)
			wantRefused(t, a, pv, localPath, a.ensureQuota(context.Background(), pv, 0), "enforced as 1.0 MiB")
		})
	}
}

// slowFixture is n volumes pv-0.. whose directories the start-up snapshot saw
// over their size, under limits it did not see (underLimits), and a walker that takes took of the agent's clock per
// directory, within the deadline it is given.
func slowFixture(t *testing.T, runner *fakeRunner, n int, took time.Duration, used func(path string) uint64) (a *QuotaAgent, paths []string, advance func(time.Duration), spent *time.Duration) {
	t.Helper()
	withFakeRunner(t, runner)
	base := t.TempDir()
	var objects []runtime.Object
	var pvs []*v1.PersistentVolume
	for i := range n {
		pv, localPath := brownfieldPV(t, base, "pv-"+strconv.Itoa(i), mib, 2*mib)
		objects, paths, pvs = append(objects, pv), append(paths, localPath), append(pvs, pv)
	}
	a = NewQuotaAgent(fake.NewSimpleClientset(objects...), base, "/exports", "example.com/nfs")
	a.SetProjectsFile(filepath.Join(base, "projects"))
	a.SetProjidFile(filepath.Join(base, "projid"))
	a.SetStateDir(t.TempDir())
	a.fsType = quota.FSTypeXFS
	a.processAllNFS = true
	writeEmptyProjectMappings(t, a)
	underLimits(t, a, runner, pvs...)
	a.primeAppliedQuotasFromDiskOnce()
	advance = stoppedClock(a)
	spent = new(time.Duration)
	a.usageWalk = func(ctx context.Context, path string) (uint64, error) {
		deadline, _ := ctx.Deadline()
		if left := time.Until(deadline); took > left+time.Second {
			*spent += left.Round(time.Second)
			advance(left.Round(time.Second))
			return 0, context.DeadlineExceeded
		}
		*spent += took
		advance(took)
		return used(path), nil
	}
	return a, paths, advance, spent
}

func quotaStatusOf(t *testing.T, a *QuotaAgent, name string) string {
	t.Helper()
	pv, err := a.client.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	return pv.Annotations[AnnotationQuotaStatus]
}

// Slow directories share one walk budget per sync pass.
func TestSyncPassWalkTimeIsBounded(t *testing.T) {
	a, paths, advance, spent := slowFixture(t, xfsHappyRunner(), 4, 40*time.Second, func(string) uint64 { return 4 * mib })
	for pass := range 8 {
		*spent = 0
		if err := a.syncAllQuotas(context.Background()); err != nil {
			t.Fatalf("sync: %v", err)
		}
		if *spent > usageWalkDeadline {
			t.Fatalf("pass %d walked for %s, budget %s", pass, *spent, usageWalkDeadline)
		}
		if pass == 0 {
			for i := range paths {
				want := "" // left for a later pass: nothing written yet
				if i == 0 {
					want = QuotaStatusFailed
				}
				if got := quotaStatusOf(t, a, "pv-"+strconv.Itoa(i)); got != want {
					t.Errorf("pv-%d status = %q, want %q", i, got, want)
				}
			}
		}
		advance(30 * time.Second)
	}
	for _, path := range paths {
		if m, ok := a.usageRefusals[path]; !ok || m.used != 4*mib {
			t.Errorf("%s was never measured: %+v", path, m)
		}
	}
}

// With passes further apart than any cached refusal lasts, a slow refused
// directory still yields to one that is waiting for its measurement.
func TestWaitingDirectoryIsNotStarved(t *testing.T) {
	a, paths, advance, _ := slowFixture(t, xfsHappyRunner(), 2, time.Minute, func(string) uint64 { return 4 * mib })
	walker := a.usageWalk
	a.usageWalk = func(ctx context.Context, path string) (uint64, error) {
		if path == paths[1] {
			return 0, ctx.Err() // empty and quick, but after the slow one
		}
		return walker(ctx, path)
	}
	for range 3 {
		if err := a.syncAllQuotas(context.Background()); err != nil {
			t.Fatalf("sync: %v", err)
		}
		advance(remeasureCeiling * 2)
	}
	if _, ok := a.appliedQuotas[paths[1]]; !ok {
		t.Fatal("the waiting directory was never measured")
	}
}

// Only refusals are reused: after a failed apply the directory is walked again.
func TestApprovalIsNotCached(t *testing.T) {
	runner := xfsHappyRunner()
	happy := runner.fn
	runner.fn = func(name string, args ...string) ([]byte, error) {
		if len(args) >= 3 && strings.HasPrefix(args[2], "limit ") {
			return nil, errors.New("simulated limit failure")
		}
		return happy(name, args...)
	}
	a, pv, localPath := snapshotFixture(t, runner, 2*mib)
	stoppedClock(a)
	walks := countWalks(a)
	refill(t, localPath, 0)
	for range 2 {
		if err := a.ensureQuota(context.Background(), pv, 0); err == nil {
			t.Fatal("expected the limit command failure")
		}
	}
	if got := walks.Load(); got != 2 {
		t.Fatalf("walks = %d, want 2", got)
	}
}

// Volume kinds of TestEverySmallDirectoryIsMeasuredInBoundedPasses.
const (
	quickFailingApply = 'A' // fits; its apply always fails, so it is walked again
	longFailingApply  = 'a' // the same, but the walk takes most of the budget
	tooSlow           = 'S' // walk never fits one budget
	quickHealthy      = 'F' // fits and applies
)

// Whatever is mixed with them, every directory that fits the walk budget is
// measured within n+1 sync passes of n volumes, and one that keeps being
// walked is walked again within n+1 passes.
func TestEverySmallDirectoryIsMeasuredInBoundedPasses(t *testing.T) {
	took := map[rune]time.Duration{
		quickFailingApply: time.Second, longFailingApply: 40 * time.Second,
		tooSlow: 2 * time.Minute, quickHealthy: time.Second,
	}
	for _, mix := range []string{"ASF", "AASF", "FSASF", "SSSF", "aaSF", "ASSaaF", "aaaaF", "SaSaSF"} {
		t.Run(mix, func(t *testing.T) {
			runner := xfsHappyRunner()
			happy := runner.fn
			var failing []string
			runner.fn = func(name string, args ...string) ([]byte, error) {
				for _, path := range failing {
					if len(args) >= 3 && strings.HasPrefix(args[2], "project -s -p "+path+" ") {
						return nil, errors.New("simulated apply failure")
					}
				}
				return happy(name, args...)
			}
			kinds := []rune(mix)
			a, paths, advance, spent := slowFixture(t, runner, len(kinds), 0, nil)
			kindOf := make(map[string]rune)
			for i, path := range paths {
				kindOf[path] = kinds[i]
				if kinds[i] == quickFailingApply || kinds[i] == longFailingApply {
					failing = append(failing, path)
				}
			}
			pass := 0
			walked := make(map[string]int) // pass of the last finished walk
			bound := len(kinds) + 1
			a.usageWalk = func(ctx context.Context, path string) (uint64, error) {
				d := took[kindOf[path]]
				deadline, _ := ctx.Deadline()
				if left := time.Until(deadline); d > left+time.Second {
					*spent += left.Round(time.Second)
					advance(left.Round(time.Second))
					return 0, context.DeadlineExceeded
				}
				*spent += d
				advance(d)
				if gap := pass - walked[path]; gap > bound {
					t.Errorf("%s (%c): walked in pass %d, %d passes after pass %d, bound %d", filepath.Base(path), kindOf[path], pass, gap, walked[path], bound)
				}
				walked[path] = pass
				return 0, nil
			}
			for pass = 1; pass <= 5*bound; pass++ {
				*spent = 0
				writeEmptyProjectMappings(t, a) // the stub keeps no row for a failed apply
				if err := a.syncAllQuotas(context.Background()); err != nil {
					t.Fatalf("sync: %v", err)
				}
				if *spent > usageWalkDeadline {
					t.Fatalf("pass %d walked for %s", pass, *spent)
				}
				if pass == bound {
					for _, path := range paths {
						if kindOf[path] != tooSlow && walked[path] == 0 {
							t.Errorf("%s (%c) not measured in %d passes", filepath.Base(path), kindOf[path], bound)
						}
					}
				}
				advance(30 * time.Second)
			}
			for _, path := range paths {
				if kindOf[path] == quickFailingApply || kindOf[path] == longFailingApply {
					if last := walked[path]; 5*bound-last > bound {
						t.Errorf("%s (%c): last walked in pass %d of %d", filepath.Base(path), kindOf[path], last, 5*bound)
					}
				}
				if m, ok := a.usageRefusals[path]; kindOf[path] == tooSlow && (!ok || !errors.Is(m.err, context.DeadlineExceeded)) {
					t.Errorf("%s: too slow directory has no deadline refusal: %+v", filepath.Base(path), m)
				}
			}
		})
	}
}

func setCapacity(t *testing.T, a *QuotaAgent, name string, size int64) {
	t.Helper()
	pvs := a.client.CoreV1().PersistentVolumes()
	pv, err := pvs.Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	pv.Spec.Capacity[v1.ResourceStorage] = *resource.NewQuantity(size, resource.DecimalSI)
	if _, err := pvs.Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update pv: %v", err)
	}
}

// A limit that covers the last measurement does not wait behind the queue.
func TestRaisedLimitDoesNotYield(t *testing.T) {
	// The snapshot holds 2 MiB, the walk finds 1.5 MiB, the limit is raised
	// from 1 MiB to 1.75 MiB: only the walk says it fits.
	a, paths, advance, _ := slowFixture(t, xfsHappyRunner(), 3, 40*time.Second, func(string) uint64 { return 3 * mib / 2 })
	if err := a.syncAllQuotas(context.Background()); err != nil {
		t.Fatalf("sync: %v", err)
	}
	setCapacity(t, a, "pv-0", 7*mib/4)
	advance(30 * time.Second)
	if err := a.syncAllQuotas(context.Background()); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := a.appliedQuotas[paths[0]].enforcedBytes; got != 7*mib/4 {
		t.Fatalf("enforced = %d, want %d", got, 7*mib/4)
	}
}

// A directory left for a later pass is not a refusal: nothing is written to
// the PV or warned until the walk has said something.
func TestDeferralDoesNotConsumeTheWarning(t *testing.T) {
	a, _, advance, _ := slowFixture(t, xfsHappyRunner(), 2, 40*time.Second, func(string) uint64 { return 4 * mib })
	rec := events.NewFake(0)
	a.SetEventRecorder(rec)
	if err := a.syncAllQuotas(context.Background()); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := quotaStatusOf(t, a, "pv-1"); got != "" {
		t.Errorf("status of a deferred PV = %q, want none", got)
	}
	if got := rec.Count("pv-1", events.QuotaShrinkRejected); got != 0 {
		t.Errorf("events for a deferred PV = %d, want 0", got)
	}
	advance(30 * time.Second)
	if err := a.syncAllQuotas(context.Background()); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := rec.Count("pv-1", events.QuotaShrinkRejected); got != 1 {
		t.Errorf("events after the measured refusal = %d, want 1 (%+v)", got, rec.Events)
	}
	if got := quotaStatusOf(t, a, "pv-1"); got != QuotaStatusFailed {
		t.Errorf("status = %q, want %q", got, QuotaStatusFailed)
	}
}

// A PV that still says applied does not keep saying so while it waits.
func TestDeferredPVDoesNotStayApplied(t *testing.T) {
	a, _, _, _ := slowFixture(t, xfsHappyRunner(), 2, 40*time.Second, func(string) uint64 { return 4 * mib })
	pvs := a.client.CoreV1().PersistentVolumes()
	pv, err := pvs.Get(context.Background(), "pv-1", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	pv.Annotations = map[string]string{AnnotationQuotaStatus: QuotaStatusApplied}
	if _, err := pvs.Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update pv: %v", err)
	}
	if err := a.syncAllQuotas(context.Background()); err != nil {
		t.Fatalf("sync: %v", err)
	}
	if got := quotaStatusOf(t, a, "pv-1"); got != QuotaStatusFailed {
		t.Errorf("status = %q, want %q", got, QuotaStatusFailed)
	}
}

// A waiting directory is walked on its turn even though it has an earlier
// refusal, ahead of the one that was walked last.
func TestWaitingDirectoryWithRefusalTakesItsTurn(t *testing.T) {
	a, paths, advance, _ := slowFixture(t, xfsHappyRunner(), 2, 40*time.Second, func(string) uint64 { return 4 * mib })
	for i := range paths {
		pv, err := a.client.CoreV1().PersistentVolumes().Get(context.Background(), "pv-"+strconv.Itoa(i), metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get pv: %v", err)
		}
		if err := a.ensureQuota(context.Background(), pv, 0); !errors.Is(err, errUnsafeShrink) {
			t.Fatalf("watch apply: %v", err)
		}
	}
	first := a.usageRefusals[paths[1]].at
	for range 2 {
		advance(remeasureCeiling)
		if err := a.syncAllQuotas(context.Background()); err != nil {
			t.Fatalf("sync: %v", err)
		}
	}
	if !a.usageRefusals[paths[1]].at.After(first) {
		t.Fatal("the waiting directory was not walked on its turn")
	}
}

// A refusal that rests on the last recorded usage says where it came from.
func TestRefusalNamesSourceOfLastRecordedUsage(t *testing.T) {
	runner := xfsHappyRunner()
	happy := runner.fn
	var reportFails atomic.Bool
	runner.fn = func(name string, args ...string) ([]byte, error) {
		if reportFails.Load() {
			return nil, errors.New("simulated report failure")
		}
		return happy(name, args...)
	}
	a, pv, localPath := snapshotFixture(t, runner, 2*mib)
	stoppedClock(a)
	refill(t, localPath, 900<<10)
	ctx := context.Background()
	if err := a.ensureQuota(ctx, pv, 0); err != nil {
		t.Fatalf("first apply: %v", err)
	}
	deletePVAndMapping(t, a, pv)
	reportFails.Store(true)
	next := withCapacity(pv, "second", 512<<10)
	wantRefused(t, a, next, localPath, a.ensureQuota(ctx, next, 0), "last recorded usage (measured at 2030-01-02T03:04:05Z) is 900.0 KiB")
}
