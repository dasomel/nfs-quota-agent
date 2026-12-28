package agent

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// ownedNoRow is pv-a, limited to 4 MiB by this process, asked to shrink to
// 1 MiB after its mapping lines were removed.
func ownedNoRow(t *testing.T) *restarted {
	t.Helper()
	f := newRestarted(t, 0)
	writeEmptyProjectMappings(t, f.a)
	setCapacity(t, f.a, "pv-a", mib)
	return f
}

// D4 (#320): a shrink of this PV's own limit over a path with no row is
// decided by what the directory measures.
func TestLostRowOwnedShrink(t *testing.T) {
	cases := map[string]struct {
		used    uint64
		walkErr error
		applied bool
		message string
	}{
		"fits":           {used: mib, applied: true},
		"does not fit":   {used: 2 * mib, message: "holds 2.0 MiB"},
		"the walk fails": {walkErr: errors.New("walk failed"), message: "walk failed"},
		"budget spent":   {walkErr: context.DeadlineExceeded, message: "deadline exceeded"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			f := ownedNoRow(t)
			walks := 0
			f.a.usageWalk = func(context.Context, string) (uint64, error) { walks++; return tc.used, tc.walkErr }
			err := f.a.ensureQuota(context.Background(), f.get(t, "pv-a"), 0)
			if walks != 1 {
				t.Fatalf("walks = %d, want 1", walks)
			}
			projects, readErr := os.ReadFile(f.a.projectsFile)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if tc.applied {
				if err != nil {
					t.Fatalf("ensureQuota: %v", err)
				}
				f.wantApplied(t, "pv-a")
				if !strings.Contains(string(projects), ":"+f.path+"\n") {
					t.Fatalf("projects = %q, want the line of %s back", projects, f.path)
				}
				return
			}
			if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), tc.message) ||
				!strings.Contains(err.Error(), "no row in the quota report") || strings.Contains(err.Error(), "yet") {
				t.Fatalf("err = %v, want errUnsafeShrink about a missing row naming %q", err, tc.message)
			}
			if got := f.a.appliedQuotas[f.path].enforcedBytes; got != 4*mib || len(projects) != 0 {
				t.Fatalf("enforced = %d, projects = %q after a refusal", got, projects)
			}
		})
	}
}

// A pass whose walk time is spent leaves the directory for a later one.
func TestLostRowOwnedShrinkPassBudgetSpent(t *testing.T) {
	f := ownedNoRow(t)
	f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked without budget"); return 0, nil }
	snap := &passUsageSnapshot{volumes: f.a.listVolumeDirs(context.Background()), walked: f.a.usageWalkLimit()}
	_, err := f.a.ensureQuotaMutatedWith(context.Background(), f.get(t, "pv-a"), 0, snap, nil)
	if !errors.Is(err, errNotMeasuredYet) || !errors.Is(err, errUnsafeShrink) {
		t.Fatalf("err = %v, want not measured yet", err)
	}
}

// A report that cannot be read still refuses without a walk, and a path with a
// row is still judged by the row.
func TestLostRowOwnedShrinkReport(t *testing.T) {
	t.Run("unreadable", func(t *testing.T) {
		f := ownedNoRow(t)
		f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked"); return 0, nil }
		runner := xfsHappyRunner()
		inner := runner.fn
		runner.fn = func(name string, args ...string) ([]byte, error) {
			if name == "xfs_quota" && len(args) > 2 && strings.HasPrefix(args[2], "report") {
				return nil, errors.New("report failed")
			}
			return inner(name, args...)
		}
		t.Cleanup(quota.SetCommandRunnerForTesting(runner))
		err := f.a.ensureQuota(context.Background(), f.get(t, "pv-a"), 0)
		if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "usage report failed") ||
			strings.Contains(err.Error(), "no entry") {
			t.Fatalf("err = %v, want refused over the failed report", err)
		}
	})
	t.Run("row present", func(t *testing.T) {
		f := newRestarted(t, 0)
		f.state.setUsedBytes(2 * mib)
		f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked"); return 0, nil }
		setCapacity(t, f.a, "pv-a", mib)
		err := f.a.ensureQuota(context.Background(), f.get(t, "pv-a"), 0)
		if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "below current usage 2.0 MiB") {
			t.Fatalf("err = %v, want refused over the row's usage", err)
		}
	})
}
