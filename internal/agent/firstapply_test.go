package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

var firstApplyBackends = []string{quota.FSTypeXFS, quota.FSTypeExt4, quota.FSTypeBtrfs}

// firstApplyFixture has one PV, a, of the given size over an empty directory,
// seen empty by the start-up snapshot.
func firstApplyFixture(t *testing.T, fsType string, size int64) (f *enforceFixture, dir string) {
	t.Helper()
	f = newEnforceFixture(t, fsType)
	if fsType == quota.FSTypeBtrfs {
		btrfsEcho(f)
	}
	writeEmptyProjectMappings(t, f.a)
	f.addPV(t, "a", "a", 1, capacity(size))
	f.a.primeAppliedQuotasFromDiskOnce()
	return f, filepath.Join(f.a.nfsBasePath, "a")
}

// btrfsEcho reads back the last limit set on subvolume a, which has a qgroup
// row only once one is set.
func btrfsEcho(f *enforceFixture) {
	limit := ""
	f.runner.fn = func(_ string, args ...string) ([]byte, error) {
		switch joined := strings.Join(args, " "); {
		case strings.HasPrefix(joined, "qgroup limit"):
			limit = args[2]
		case strings.HasPrefix(joined, "qgroup show -re") && limit != "":
			return []byte("0/256 1 1 " + limit + " none a\n"), nil
		}
		return nil, nil
	}
}

// #311: the directory was empty when the agent started and got its data
// afterwards, so the start-up snapshot says 0 B.
func TestFirstApplyRefusesDataWrittenAfterStart(t *testing.T) {
	for _, fsType := range firstApplyBackends {
		t.Run(fsType, func(t *testing.T) {
			f, dir := firstApplyFixture(t, fsType, mib)
			writeFile(t, filepath.Join(dir, "data"), 2*mib)
			err := f.a.ensureQuota(context.Background(), f.pv(t, "a"), 0)
			wantRefused(t, f.a, f.pv(t, "a"), dir, err, "holds 2.0 MiB")
			if n := f.applyCalls(); n != 0 {
				t.Errorf("quota was set on a refused directory: %v", f.runner.callsSnapshot())
			}
			for _, c := range f.runner.callsSnapshot() {
				if strings.HasPrefix(strings.Join(c.args, " "), "qgroup limit") {
					t.Errorf("quota was set on a refused directory: %v", c.args)
				}
			}
		})
	}
}

// A directory that appeared after the start has no snapshot entry at all.
func TestFirstApplyRefusesDirectoryCreatedAfterStart(t *testing.T) {
	f, _ := firstApplyFixture(t, quota.FSTypeXFS, mib)
	f.addPV(t, "late", "late", 1, capacity(mib))
	dir := filepath.Join(f.a.nfsBasePath, "late")
	writeFile(t, filepath.Join(dir, "data"), 2*mib)
	err := f.a.ensureQuota(context.Background(), f.pv(t, "late"), 0)
	wantRefused(t, f.a, f.pv(t, "late"), dir, err, "holds 2.0 MiB")
}

// An empty directory costs one name read: no walk and no report before the
// apply.
func TestFirstApplyOfEmptyDirectoryDoesNotWalk(t *testing.T) {
	for _, fsType := range firstApplyBackends {
		t.Run(fsType, func(t *testing.T) {
			f, _ := firstApplyFixture(t, fsType, mib)
			walks := countWalks(f.a)
			before := len(f.runner.callsSnapshot())
			if err := f.a.ensureQuota(context.Background(), f.pv(t, "a"), 0); err != nil {
				t.Fatalf("ensureQuota: %v", err)
			}
			if n := walks.Load(); n != 0 {
				t.Errorf("walks = %d, want 0", n)
			}
			if got := len(f.runner.callsSnapshot()) - before; fsType == quota.FSTypeXFS && got != 3 {
				t.Errorf("commands = %d, want 3 (limit, project, read-back)", got)
			}
		})
	}
}

// A directory with no project and N files costs one walk of N+1 entries and no
// command when it is refused.
func TestFirstApplyOfFilledDirectoryWalksItOnce(t *testing.T) {
	const files = 200
	f, dir := firstApplyFixture(t, quota.FSTypeXFS, 1024)
	for i := range files {
		writeFile(t, filepath.Join(dir, strconv.Itoa(i)), 1)
	}
	walks, entries := 0, 0
	f.a.usageWalk = func(ctx context.Context, path string) (uint64, error) {
		walks++
		counting := &expiringContext{Context: ctx, left: 1 << 30}
		used, err := walkUsage(counting, path)
		entries += counting.checks
		return used, err
	}
	before := len(f.runner.callsSnapshot())
	if err := f.a.ensureQuota(context.Background(), f.pv(t, "a"), 0); !errors.Is(err, errUnsafeShrink) {
		t.Fatalf("err = %v, want errUnsafeShrink", err)
	}
	if walks != 1 || entries != files+1 {
		t.Errorf("walks = %d, entries = %d, want 1 and %d", walks, entries, files+1)
	}
	if got := len(f.runner.callsSnapshot()) - before; got != 0 {
		t.Errorf("commands = %d, want 0", got)
	}
}

// XFS and ext4 enforce whole KB: 1,000,000 bytes is enforced as 999,424. btrfs
// enforces the bytes asked for.
func TestFirstApplyComparesWithEnforcedValue(t *testing.T) {
	for _, fsType := range firstApplyBackends {
		enforced := uint64(999_424)
		if fsType == quota.FSTypeBtrfs {
			enforced = 1_000_000
		}
		for name, tc := range map[string]struct {
			used    uint64
			refused bool
		}{
			"below": {enforced - 1, false},
			"equal": {enforced, false},
			"above": {enforced + 1, true},
		} {
			t.Run(fsType+"/"+name, func(t *testing.T) {
				f, dir := firstApplyFixture(t, fsType, 1_000_000)
				writeFile(t, filepath.Join(dir, "data"), 1)
				f.a.usageWalk = func(context.Context, string) (uint64, error) { return tc.used, nil }
				err := f.a.ensureQuota(context.Background(), f.pv(t, "a"), 0)
				if tc.refused {
					wantRefused(t, f.a, f.pv(t, "a"), dir, err, "more than the requested")
				} else if err != nil {
					t.Fatalf("ensureQuota: %v", err)
				}
			})
		}
	}
}

func TestFirstApplyCountsHardLinksOnce(t *testing.T) {
	f, dir := firstApplyFixture(t, quota.FSTypeXFS, mib+mib/2)
	writeFile(t, filepath.Join(dir, "data"), mib)
	if err := os.Link(filepath.Join(dir, "data"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := f.a.ensureQuota(context.Background(), f.pv(t, "a"), 0); err != nil {
		t.Fatalf("ensureQuota: %v", err)
	}
}

// A directory the pass has no time for is not applied and shows no status; an
// empty one behind it does not wait, and the next pass decides the first.
func TestFirstApplyDeferredByBudget(t *testing.T) {
	for name, tc := range map[string]struct {
		used uint64
		want string
	}{"fits": {mib / 2, QuotaStatusApplied}, "too large": {4 * mib, QuotaStatusFailed}} {
		t.Run(name, func(t *testing.T) {
			withFakeRunner(t, xfsHappyRunner())
			a, paths, advance, _ := slowFixture(t, 3, 40*time.Second, func(string) uint64 { return tc.used })
			clear(a.priorUsageFromDisk) // the data came after the start
			if err := os.Remove(filepath.Join(paths[2], "existing-data.bin")); err != nil {
				t.Fatal(err)
			}
			if err := a.syncAllQuotas(context.Background()); err != nil {
				t.Fatalf("sync: %v", err)
			}
			for i, want := range []string{tc.want, "", QuotaStatusApplied} {
				if got := quotaStatusOf(t, a, "pv-"+strconv.Itoa(i)); got != want {
					t.Errorf("pass 0: pv-%d status = %q, want %q", i, got, want)
				}
			}
			if _, ok := a.appliedQuotas[paths[1]]; ok {
				t.Fatal("a directory not measured yet was applied")
			}
			advance(30 * time.Second)
			if err := a.syncAllQuotas(context.Background()); err != nil {
				t.Fatalf("sync: %v", err)
			}
			if got := quotaStatusOf(t, a, "pv-1"); got != tc.want {
				t.Errorf("pass 1: pv-1 status = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestFirstApplyRefusalClears(t *testing.T) {
	for name, fix := range map[string]func(t *testing.T, f *enforceFixture, dir string, advance func(time.Duration)){
		"the directory is emptied": func(t *testing.T, _ *enforceFixture, dir string, _ func(time.Duration)) {
			if err := os.Remove(filepath.Join(dir, "data")); err != nil {
				t.Fatal(err)
			}
		},
		"data is removed": func(t *testing.T, _ *enforceFixture, dir string, advance func(time.Duration)) {
			if err := os.Remove(filepath.Join(dir, "data")); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, "small"), 1)
			advance(remeasureCeiling)
		},
		"the PV is enlarged": func(t *testing.T, f *enforceFixture, _ string, _ func(time.Duration)) {
			setCapacity(t, f.a, "a", 4*mib)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f, dir := firstApplyFixture(t, quota.FSTypeXFS, mib)
			advance := stoppedClock(f.a)
			writeFile(t, filepath.Join(dir, "data"), 2*mib)
			f.sync(t)
			f.statusOf(t, "a", QuotaStatusFailed, v1alpha1.ReasonUnsafeShrinkRejected)
			fix(t, f, dir, advance)
			f.sync(t)
			f.statusOf(t, "a", QuotaStatusApplied, "")
		})
	}
}

// Once a limit is set the directory is not walked again, before or after a
// restart, however much it holds.
func TestFirstApplyIsNotRepeated(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		t.Run(fsType, func(t *testing.T) {
			f, dir := firstApplyFixture(t, fsType, 4*mib)
			writeFile(t, filepath.Join(dir, "data"), mib)
			walks := countWalks(f.a)
			for range 3 {
				f.sync(t)
			}
			writeFile(t, filepath.Join(dir, "more"), mib)
			f.sync(t)
			if n := walks.Load(); n != 1 {
				t.Errorf("walks = %d, want 1", n)
			}
			f.a.appliedQuotas = map[string]appliedQuota{} // restarted, not primed
			f.a.priorUsageFromDisk = map[string]uint64{}
			f.a.primed = false
			f.sync(t)
			if n := walks.Load(); n != 1 {
				t.Errorf("walks after restart = %d, want 1", n)
			}
			f.statusOf(t, "a", QuotaStatusApplied, "")
		})
	}
}

// An apply that failed leaves this PV's mapping line and no limit; data written
// before the retry is still measured.
func TestFirstApplyRetryAfterFailedApplyMeasures(t *testing.T) {
	f, dir := firstApplyFixture(t, quota.FSTypeXFS, mib)
	fail := true
	f.failOn("limit -p", &fail, "boom", errors.New("limit failed"))
	if err := f.a.ensureQuota(context.Background(), f.pv(t, "a"), 0); err == nil {
		t.Fatal("apply succeeded")
	}
	if !strings.Contains(f.mappings(t), dir) {
		t.Fatalf("no mapping line was left: %s", f.mappings(t))
	}
	fail = false
	writeFile(t, filepath.Join(dir, "data"), 2*mib)
	err := f.a.ensureQuota(context.Background(), f.pv(t, "a"), 0)
	wantRefused(t, f.a, f.pv(t, "a"), dir, err, "holds 2.0 MiB")
}

// A walk that cannot finish refuses, and names no recorded usage as its reason.
func TestFirstApplyFailedWalkRefuses(t *testing.T) {
	f, dir := firstApplyFixture(t, quota.FSTypeXFS, mib)
	writeFile(t, filepath.Join(dir, "data"), 1)
	f.a.usageWalk = func(context.Context, string) (uint64, error) { return 0, errors.New("unreadable") }
	err := f.a.ensureQuota(context.Background(), f.pv(t, "a"), 0)
	wantRefused(t, f.a, f.pv(t, "a"), dir, err, "refusing because what it holds is unknown")
}

// The report cannot name a directory without a mapping line, so its failure
// does not matter there; with a line it refuses (#90(b)).
func TestFirstApplyWithUnreadableReport(t *testing.T) {
	for name, mapped := range map[string]bool{"no mapping line": false, "own mapping line": true} {
		t.Run(name, func(t *testing.T) {
			f, dir := firstApplyFixture(t, quota.FSTypeXFS, 4*mib)
			writeFile(t, filepath.Join(dir, "data"), mib)
			if mapped {
				project := f.a.getProjectName(f.pv(t, "a"))
				id := strconv.FormatUint(uint64(f.a.hashProjectName(project)), 10)
				for path, line := range map[string]string{f.a.projectsFile: id + ":" + dir, f.a.projidFile: project + ":" + id} {
					if err := os.WriteFile(path, []byte(line+"\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			reads := 0
			inner := f.runner.fn
			f.runner.fn = func(n string, args ...string) ([]byte, error) {
				// The first report is the guard's; later ones are the read-back.
				if joined := strings.Join(args, " "); strings.Contains(joined, "report") {
					if reads++; reads == 1 && mapped {
						return nil, errors.New("report failed")
					}
				}
				return inner(n, args...)
			}
			err := f.a.ensureQuota(context.Background(), f.pv(t, "a"), 0)
			if mapped {
				wantRefused(t, f.a, f.pv(t, "a"), dir, err, "could not be determined")
			} else if err != nil {
				t.Fatalf("ensureQuota: %v", err)
			}
		})
	}
}

// A volume that already has a limit is not a first apply: raising it works even
// though the report says it holds more than the new limit.
func TestFirstApplyDoesNotGuardGrowOfAnExistingLimit(t *testing.T) {
	f, dir := firstApplyFixture(t, quota.FSTypeXFS, mib)
	writeFile(t, filepath.Join(dir, "data"), 1)
	f.sync(t)
	f.state.setUsedBytes(4 * mib)
	walks := countWalks(f.a)
	setCapacity(t, f.a, "a", 2*mib)
	f.sync(t)
	f.statusOf(t, "a", QuotaStatusApplied, "")
	if n := walks.Load(); n != 0 {
		t.Errorf("walks = %d, want 0", n)
	}
}

// A btrfs qgroup row is the usage: it decides without a walk.
func TestFirstApplyUsesBtrfsQgroupRow(t *testing.T) {
	f, dir := firstApplyFixture(t, quota.FSTypeBtrfs, mib)
	writeFile(t, filepath.Join(dir, "data"), 1)
	f.runner.fn = func(string, ...string) ([]byte, error) {
		return []byte("0/256 4194304 4194304 none none a\n"), nil
	}
	walks := countWalks(f.a)
	err := f.a.ensureQuota(context.Background(), f.pv(t, "a"), 0)
	wantRefused(t, f.a, f.pv(t, "a"), dir, err, "below current usage 4.0 MiB")
	if n := walks.Load(); n != 0 {
		t.Errorf("walks = %d, want 0", n)
	}
}
