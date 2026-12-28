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
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// A PV that appears after the agent's first list, on a directory nothing is
// known about, has a non-empty directory measured first (D51, #385).

const unmeasuredLog = "Applying a quota without knowing what the directory holds"

// put leaves a file in the directory, so it is not empty.
func put(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "data"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newcomer deletes pv-0, which was applied, and its limit, and creates name
// with 1,000,000 on its directory. The mapping lines and the tag stay, so the
// report has a row for the path with no limit and nothing used: what it shows
// of data written before tagging. It returns name's project ID.
func (f *ownerFixture) newcomer(t *testing.T, name string) string {
	t.Helper()
	old := f.pv(t, "pv-0")
	next := old.DeepCopy()
	next.Name, next.UID, next.ResourceVersion = name, "new", ""
	delete(next.Annotations, AnnotationQuotaStatus)
	pvs := f.client.CoreV1().PersistentVolumes()
	if err := pvs.Delete(context.Background(), old.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	f.a.forgetAppliedQuotaForPV(old)
	if _, err := pvs.Create(context.Background(), next, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.setLimit(t, f.own, 0)
	setCapacity(t, f.a, name, 1_000_000)
	put(t, f.paths[0])
	return strconv.FormatUint(uint64(f.a.hashProjectName(f.a.getProjectName(f.pv(t, name)))), 10)
}

// walkingPartly makes every walk fail after *data bytes, and counts them.
func (f *ownerFixture) walkingPartly(data *uint64) (walks *int, clock *time.Time) {
	walks, clock = f.walking(data)
	f.a.usageWalk = func(context.Context, string) (uint64, error) { *walks++; return *data, context.DeadlineExceeded }
	return walks, clock
}

// refusesNewcomer tries name three times and wants nothing applied after one
// walk.
func (f *ownerFixture) refusesNewcomer(t *testing.T, name string, unknown bool, walks *int) {
	t.Helper()
	for range 3 {
		limits, err := f.try(t, name, unknown)
		if !errors.Is(err, errUnsafeShrink) || limits != "" || *walks != 1 {
			t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
		}
	}
	f.statusOf(t, name, QuotaStatusFailed, "UnsafeShrinkRejected")
}

// The same name again takes the row's own project; the unknown policy is only
// that case, another project's row is withheld there before (D21).
func TestNewPVOnUnseenDataIsRefused(t *testing.T) {
	check := func(t *testing.T, f *ownerFixture, name string, unknown bool) {
		id := f.newcomer(t, name)
		data := uint64(1_500_000)
		walks, clock := f.walking(&data)
		f.refusesNewcomer(t, name, unknown, walks)
		*clock = clock.Add(remeasureCeiling)
		data = 500_000
		if limits, err := f.try(t, name, unknown); err != nil || limits != id+"=976" || *walks != 2 {
			t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
		}
	}
	t.Run("same name", func(t *testing.T) {
		underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) { check(t, f, "pv-0", unknown) })
	})
	t.Run("another name", func(t *testing.T) {
		forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) { check(t, f, "pv-new", false) })
	})
}

// No line, no row: a directory the old PV's mapping is gone from.
func TestNewPVWithoutARowIsMeasured(t *testing.T) {
	underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) {
		f.newcomer(t, "pv-0")
		f.write(t, f.a.projectsFile, "")
		f.write(t, f.a.projidFile, "")
		delete(f.tags, f.paths[0])
		data := uint64(1_500_000)
		walks, _ := f.walking(&data)
		f.refusesNewcomer(t, "pv-0", unknown, walks)
	})
}

func TestNewPVWhoseDataFitsIsWalkedOnce(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		id := f.newcomer(t, "pv-new")
		data := uint64(500_000)
		walks, _ := f.walking(&data)
		applies := f.applies()
		f.syncs(t, 4)
		if got := f.limitArgs(applies); got != id+"=976" || *walks != 1 {
			t.Fatalf("limits %q, walks %d", got, *walks)
		}
		f.statusOf(t, "pv-new", QuotaStatusApplied, "")
	})
}

func TestNewEmptyPVIsNotWalked(t *testing.T) {
	underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) {
		f.newcomer(t, "pv-0")
		if err := os.Remove(filepath.Join(f.paths[0], "data")); err != nil {
			t.Fatal(err)
		}
		// The fixture's walk fails the test.
		if limits, err := f.try(t, "pv-0", unknown); err != nil || limits != f.own+"=976" {
			t.Fatalf("limits %q, err %v", limits, err)
		}
		if len(f.a.usageDeferred) != 0 {
			t.Fatalf("queued: %v", f.a.usageDeferred)
		}
	})
}

// A walk that cannot finish proves nothing against a sum that fits: applied as
// before, warned once, not walked again and not remembered as a refusal.
func TestNewPVOnAnUnfinishedWalkThatFits(t *testing.T) {
	underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) {
		f.newcomer(t, "pv-0")
		data := uint64(500_000)
		walks, _ := f.walkingPartly(&data)
		kernel, failing := f.runner.fn, true
		f.runner.fn = func(name string, args ...string) ([]byte, error) {
			limit := name == "setquota" || name == "xfs_quota" && len(args) > 2 && strings.HasPrefix(args[2], "limit ")
			if failing && limit {
				return nil, errors.New("no")
			}
			return kernel(name, args...)
		}
		if _, err := f.try(t, "pv-0", unknown); err == nil || *walks != 1 {
			t.Fatalf("walks %d, err %v", *walks, err)
		}
		failing = false
		if _, err := f.try(t, "pv-0", unknown); err != nil || *walks != 1 {
			t.Fatalf("walks %d, err %v", *walks, err)
		}
		f.statusOf(t, "pv-0", QuotaStatusApplied, "")
		if len(f.a.usageRefusals) != 0 {
			t.Fatalf("refusals: %v", f.a.usageRefusals)
		}
		if got := strings.Count(f.logs.String(), unmeasuredLog); got != 1 {
			t.Fatalf("warned %d times:\n%s", got, f.logs.String())
		}
		// Nothing is left for a later grow or restart of its own limit.
		setCapacity(t, f.a, "pv-0", 2_000_000)
		f.syncs(t, 2)
		if *walks != 1 {
			t.Fatalf("walks %d", *walks)
		}
	})
}

// The sum that let one size through does not let a smaller one through, and
// says nothing for another PV.
func TestAcceptedLookIsOfItsSizeAndPV(t *testing.T) {
	for name, c := range map[string]struct {
		change func(t *testing.T, f *ownerFixture)
		walks  int
	}{
		"smaller size": {func(t *testing.T, f *ownerFixture) { setCapacity(t, f.a, "pv-0", 400_000) }, 2},
		"another PV": {func(t *testing.T, f *ownerFixture) {
			f.change(t, "pv-0", func(pv *v1.PersistentVolume) { pv.UID = "newer" })
		}, 2},
		"same": {func(*testing.T, *ownerFixture) {}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.newcomer(t, "pv-0")
				data := uint64(500_000)
				walks, clock := f.walkingPartly(&data)
				kernel := f.runner.fn
				f.runner.fn = func(name string, args ...string) ([]byte, error) {
					if name == "setquota" || name == "xfs_quota" && len(args) > 2 && strings.HasPrefix(args[2], "limit ") {
						return nil, errors.New("no")
					}
					return kernel(name, args...)
				}
				if _, err := f.try(t, "pv-0", false); err == nil || *walks != 1 {
					t.Fatalf("walks %d, err %v", *walks, err)
				}
				*clock = clock.Add(remeasureCeiling)
				c.change(t, f)
				if _, err := f.try(t, "pv-0", false); err == nil || *walks != c.walks {
					t.Fatalf("walks %d, want %d, err %v", *walks, c.walks, err)
				}
			})
		})
	}
}

// The sum of an unfinished walk that is already too large is proof. A capacity
// above it is walked again, and applied if that walk's sum fits.
func TestNewPVOnAnUnfinishedWalkOverTheLimit(t *testing.T) {
	underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) {
		f.newcomer(t, "pv-0")
		data := uint64(1_500_000)
		walks, clock := f.walkingPartly(&data)
		f.refusesNewcomer(t, "pv-0", unknown, walks)
		*clock = clock.Add(remeasureCeiling)
		if limits, err := f.try(t, "pv-0", unknown); !errors.Is(err, errUnsafeShrink) || limits != "" || *walks != 2 {
			t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
		}
		setCapacity(t, f.a, "pv-0", 2_000_000)
		if limits, err := f.try(t, "pv-0", unknown); err != nil || limits != f.own+"=1953" || *walks != 3 {
			t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
		}
	})
}

// The pass's walk time is spent: wait, with no status, as any walk does (D13).
func TestNewPVWaitsForItsWalk(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.newcomer(t, "pv-new")
		data := uint64(1_500_000)
		walks, _ := f.walking(&data)
		f.a.usageDeferred, f.a.usagePass = map[string]uint64{"/elsewhere": 1}, 1
		applies := f.applies()
		f.sync(t)
		if f.applies() != applies || *walks != 0 {
			t.Fatalf("limits %q, walks %d", f.limitArgs(applies), *walks)
		}
		f.statusOf(t, "pv-new", "", "")
		f.syncs(t, 2)
		if f.applies() != applies || *walks != 1 {
			t.Fatalf("limits %q, walks %d", f.limitArgs(applies), *walks)
		}
		f.statusOf(t, "pv-new", QuotaStatusFailed, "UnsafeShrinkRejected")
	})
}

// PVs of the first list are left to the start-up snapshot, whatever the
// directory holds. The fixture's walk fails the test.
func TestPVsOfTheFirstListAreNotLookedAt(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, f *ownerFixture){
		"grow": func(t *testing.T, f *ownerFixture) { setCapacity(t, f.a, "pv-0", 2_000_000) },
		"restart": func(t *testing.T, f *ownerFixture) {
			f.restart(t, 0)
			f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked"); return 0, nil }
		},
		"first applied long after the start": func(t *testing.T, f *ownerFixture) {
			f.forget(t)
			f.removeLimit(t, f.own)
		},
		// Before the first list nothing is known to be new.
		"watch event before the first list": func(t *testing.T, f *ownerFixture) {
			f.forget(t)
			f.removeLimit(t, f.own)
			f.a.boundAtStart = nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				put(t, f.paths[0])
				change(t, f)
				if _, err := f.try(t, "pv-0", false); err != nil {
					t.Fatal(err)
				}
				f.statusOf(t, "pv-0", QuotaStatusApplied, "")
			})
		})
	}
}

// For a PV of the first list the row approves as before, also with nothing used
// and more seen at start-up.
func TestRowStillApprovesForPVsOfTheFirstList(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.setLimit(t, f.own, 0)
		delete(f.a.appliedQuotas, f.paths[0])
		delete(f.a.quotaOwners, "pv-0")
		f.a.priorUsageFromDisk[f.paths[0]] = 2_000_000
		// The fixture's walk fails the test.
		if limits, err := f.try(t, "pv-0", false); err != nil || limits != f.own+"=976" {
			t.Fatalf("limits %q, err %v", limits, err)
		}
	})
}

// The directory's own row with something used, or a limit, is knowledge: no
// walk, and usage above the size is refused.
func TestNewPVWithARowOfItsOwn(t *testing.T) {
	for name, c := range map[string]struct {
		usedKiB, limitKiB int64
		refused           bool
	}{
		"used, fits":      {usedKiB: 500},
		"used, too much":  {usedKiB: 1500, refused: true},
		"a limit, unused": {limitKiB: 2000},
	} {
		t.Run(name, func(t *testing.T) {
			underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) {
				f.newcomer(t, "pv-0")
				f.used[f.own] = c.usedKiB
				if c.limitKiB > 0 {
					f.setLimit(t, f.own, c.limitKiB)
				}
				limits, err := f.try(t, "pv-0", unknown)
				switch {
				case c.refused:
					if !errors.Is(err, errUnsafeShrink) || limits != "" {
						t.Fatalf("limits %q, err %v", limits, err)
					}
				case unknown && c.limitKiB > 0:
					// The limit found is kept while the policy is unknown.
					if !errors.Is(err, errPolicyUnavailable) {
						t.Fatalf("limits %q, err %v", limits, err)
					}
				case err != nil || limits != f.own+"=976":
					t.Fatalf("limits %q, err %v", limits, err)
				}
			})
		})
	}
}

// What made a directory suspicious before stays strict: a failed walk refuses.
// The row with nothing used does not approve for a new PV there either.
func TestNewPVWithSuspiciousStartUpUsageStaysStrict(t *testing.T) {
	underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) {
		f.newcomer(t, "pv-0")
		f.a.priorUsageFromDisk[f.paths[0]] = 2_000_000
		data := uint64(500_000)
		walks, _ := f.walkingPartly(&data)
		f.refusesNewcomer(t, "pv-0", unknown, walks)
		// The strict rule alone judged it.
		if len(f.a.usageLooks) != 0 || strings.Contains(f.logs.String(), unmeasuredLog) {
			t.Fatalf("looked: %v", f.a.usageLooks)
		}
	})
}

// A row with a limit is knowledge on the strict path too.
func TestNewPVRowWithALimitApprovesSuspiciousStartUpUsage(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.newcomer(t, "pv-0")
		f.setLimit(t, f.own, 2000)
		f.a.priorUsageFromDisk[f.paths[0]] = 2_000_000
		// The fixture's walk fails the test.
		if limits, err := f.try(t, "pv-0", false); err != nil || limits != f.own+"=976" {
			t.Fatalf("limits %q, err %v", limits, err)
		}
	})
}

// On the strict path the row still approves with something used, and with
// nothing used where a limit is known to be in force.
func TestNewPVRowApprovesOnTheStrictPath(t *testing.T) {
	for name, known := range map[string]func(t *testing.T, f *ownerFixture){
		"used": func(_ *testing.T, f *ownerFixture) {
			f.used[f.own] = 500
			f.a.priorUsageFromDisk[f.paths[0]] = 2_000_000
		},
		"start-up limit": func(t *testing.T, f *ownerFixture) {
			dir, err := os.Lstat(f.paths[0])
			if err != nil {
				t.Fatal(err)
			}
			f.a.priorEnforcedFromDisk[f.paths[0]] = startupLimit{bytes: 2_000_000, dir: dir}
		},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.newcomer(t, "pv-0")
				known(t, f)
				// The fixture's walk fails the test.
				if limits, err := f.try(t, "pv-0", false); err != nil || limits != f.own+"=976" {
					t.Fatalf("limits %q, err %v", limits, err)
				}
			})
		})
	}
}

// A limit known to be in force, here one seen at start-up on the directory, is
// not looked behind: a grow over it is applied as before.
func TestNewPVOverAKnownLimitIsNotLookedAt(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.newcomer(t, "pv-0")
		dir, err := os.Lstat(f.paths[0])
		if err != nil {
			t.Fatal(err)
		}
		f.a.priorEnforcedFromDisk[f.paths[0]] = startupLimit{bytes: 500_000, dir: dir}
		// The fixture's walk fails the test.
		if limits, err := f.try(t, "pv-0", false); err != nil || limits != f.own+"=976" {
			t.Fatalf("limits %q, err %v", limits, err)
		}
	})
}

// A limit found under an unknown policy is applied again as it is, whatever the
// directory holds.
func TestNewPVKeepsALimitFoundUnderAnUnknownPolicy(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.newcomer(t, "pv-0")
		f.setLimit(t, f.own, 500)
		f.used[f.own] = 600
		limits, err := f.try(t, "pv-0", true)
		if !errors.Is(err, errPolicyUnavailable) || limits != f.own+"=500" {
			t.Fatalf("limits %q, err %v", limits, err)
		}
	})
}

// Once applied, a new PV is as any other. The path's entry can go while the PV
// stays, when another PV of the path is deleted unseen by the watch
// (takeDeletedOwnerLocked): its limit is then applied again without a look.
func TestAppliedNewPVIsNotLookedAtAgain(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.newcomer(t, "pv-0")
		if err := os.Remove(filepath.Join(f.paths[0], "data")); err != nil {
			t.Fatal(err)
		}
		if _, err := f.try(t, "pv-0", false); err != nil {
			t.Fatal(err)
		}
		delete(f.a.appliedQuotas, f.paths[0])
		f.setLimit(t, f.own, 0)
		put(t, f.paths[0])
		// The fixture's walk fails the test.
		if limits, err := f.try(t, "pv-0", false); err != nil || limits != f.own+"=976" {
			t.Fatalf("limits %q, err %v", limits, err)
		}
	})
}

// A row that is not the directory's own, here what was counted before the
// directory was recreated, is not asked.
func TestNewPVWithAnotherRowIsMeasured(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.newcomer(t, "pv-0")
		delete(f.tags, f.paths[0])
		f.used[f.own] = 100
		data := uint64(1_500_000)
		walks, _ := f.walking(&data)
		f.refusesNewcomer(t, "pv-0", false, walks)
	})
}

// A size below a limit seen at start-up is the shrink guard's, which is strict,
// also where an unknown policy finds no limit in force.
func TestNewPVShrinkingAStartUpLimitStaysStrict(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.newcomer(t, "pv-0")
		f.write(t, f.a.projectsFile, "4343:"+f.paths[0]+"\n")
		delete(f.tags, f.paths[0])
		dir, err := os.Lstat(f.paths[0])
		if err != nil {
			t.Fatal(err)
		}
		f.a.priorEnforcedFromDisk[f.paths[0]] = startupLimit{bytes: 2_000_000, dir: dir}
		data := uint64(500_000)
		walks, _ := f.walkingPartly(&data)
		f.refusesNewcomer(t, "pv-0", true, walks)
		if len(f.a.usageLooks) != 0 || strings.Contains(f.logs.String(), unmeasuredLog) {
			t.Fatalf("looked: %v", f.a.usageLooks)
		}
	})
}

// What a look kept goes with the path, and with the apply.
func TestNewPVLookIsForgotten(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.newcomer(t, "pv-new")
		data := uint64(1_500_000)
		f.walking(&data)
		f.sync(t)
		if len(f.a.usageLooks) != 1 {
			t.Fatalf("kept: %v", f.a.usageLooks)
		}
		setCapacity(t, f.a, "pv-new", 2_000_000)
		f.sync(t)
		if len(f.a.usageLooks) != 0 {
			t.Fatalf("kept after the apply: %v", f.a.usageLooks)
		}
		f.a.usageLooks[f.paths[0]] = usageMeasurement{}
		if err := f.client.CoreV1().PersistentVolumes().Delete(context.Background(), "pv-new", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		f.sync(t)
		if len(f.a.usageLooks) != 0 {
			t.Fatalf("kept after the PV: %v", f.a.usageLooks)
		}
	})
}

// Another PV on the same directory is not the one that was looked at, and a
// look that found too much is walked again even if a row shows up meanwhile.
func TestNewPVLookIsOfOnePV(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.newcomer(t, "pv-0")
		data := uint64(1_500_000)
		walks, clock := f.walkingPartly(&data)
		f.refusesNewcomer(t, "pv-0", false, walks)
		*clock = clock.Add(remeasureCeiling)
		f.used[f.own] = 100
		if limits, err := f.try(t, "pv-0", false); !errors.Is(err, errUnsafeShrink) || limits != "" || *walks != 2 {
			t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
		}
		f.used[f.own] = 0
		f.change(t, "pv-0", func(pv *v1.PersistentVolume) { pv.UID = "newer" })
		if _, err := f.try(t, "pv-0", false); !errors.Is(err, errUnsafeShrink) || *walks != 3 {
			t.Fatalf("walks %d, err %v", *walks, err)
		}
	})
}

// The look reads the report before the apply writes the mapping: what it read
// must not be what a later PV of the same sync is judged by.
func TestNewPVLookDoesNotFillThePassReport(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		id := f.newcomer(t, "pv-new")
		f.write(t, f.a.projectsFile, "")
		f.write(t, f.a.projidFile, "")
		delete(f.tags, f.paths[0])
		later := f.pv(t, "pv-new").DeepCopy()
		later.Name, later.UID, later.ResourceVersion = "pv-z", "z", ""
		if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), later, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		setCapacity(t, f.a, "pv-z", 500_000)
		data := uint64(100_000)
		f.walking(&data)
		f.used[id] = 100
		f.sync(t)
		// Refused over the mapping, which only the report with the new row lets
		// the guard get to.
		f.statusOf(t, "pv-z", QuotaStatusFailed, "EnforcementFailed")
	})
}

// Out of walk time, an earlier proof still stands.
func TestNewPVKeepsItsRefusalWhileWaiting(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.newcomer(t, "pv-new")
		data := uint64(1_500_000)
		walks, clock := f.walking(&data)
		f.sync(t)
		*clock = clock.Add(remeasureCeiling)
		f.a.usageDeferred = map[string]uint64{"/elsewhere": 1}
		applies := f.applies()
		f.sync(t)
		if f.applies() != applies || *walks != 1 {
			t.Fatalf("limits %q, walks %d", f.limitArgs(applies), *walks)
		}
		if !strings.Contains(f.read(t, f.auditPath), "holds 1.4 MiB") || strings.Contains(f.read(t, f.auditPath), "not measured yet") {
			t.Fatalf("audit:\n%s", f.read(t, f.auditPath))
		}
	})
}

// A sum taken while the directory was replaced is of neither.
func TestNewPVDirectoryReplacedDuringTheWalk(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.newcomer(t, "pv-new")
		data := uint64(1_500_000)
		walks, _ := f.walking(&data)
		f.a.usageWalk = func(context.Context, string) (uint64, error) {
			*walks++
			if err := os.Rename(f.paths[0], f.paths[0]+".old"); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(f.paths[0], 0o755); err != nil {
				t.Fatal(err)
			}
			put(t, f.paths[0])
			return 500_000, nil
		}
		if limits, err := f.try(t, "pv-new", false); err == nil || limits != "" || *walks != 1 {
			t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
		}
		if len(f.a.usageLooks) != 0 {
			t.Fatalf("kept: %v", f.a.usageLooks)
		}
	})
}

// refused leaves pv-0 as a restart finds a refused volume: data, no line, no
// limit, and the status that says why. The agent is new, before its first list.
func (f *ownerFixture) refusedBeforeRestart(t *testing.T, reason string) {
	t.Helper()
	f.removeLimit(t, f.own)
	f.write(t, f.a.projectsFile, "")
	f.write(t, f.a.projidFile, "")
	delete(f.tags, f.paths[0])
	put(t, f.paths[0])
	f.says(t, QuotaStatusFailed, reason)
	f.restart(t, 0)
}

func (f *ownerFixture) says(t *testing.T, status, reason string) {
	t.Helper()
	f.change(t, "pv-0", func(pv *v1.PersistentVolume) {
		pv.Annotations = map[string]string{AnnotationQuotaStatus: status, AnnotationQuotaStatusReason: reason}
	})
}

func (f *ownerFixture) list(t *testing.T) {
	t.Helper()
	pvs, err := f.client.CoreV1().PersistentVolumes().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.a.noteBoundPaths(pvs.Items)
}

const shrinkReason = "UnsafeShrinkRejected"

func TestRefusedPVIsLookedAtAfterARestart(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.refusedBeforeRestart(t, shrinkReason)
		data := uint64(1_500_000)
		walks, clock := f.walking(&data)
		applies := f.applies()
		f.syncs(t, 3)
		if f.applies() != applies || *walks != 1 {
			t.Fatalf("limits %q, walks %d", f.limitArgs(applies), *walks)
		}
		f.statusOf(t, "pv-0", QuotaStatusFailed, shrinkReason)
		*clock = clock.Add(remeasureCeiling)
		data = 500_000
		f.syncs(t, 3)
		if got := f.limitArgs(applies); got != f.own+"=976" || *walks != 2 {
			t.Fatalf("limits %q, walks %d", got, *walks)
		}
		f.statusOf(t, "pv-0", QuotaStatusApplied, "")
	})
}

// The restart stays the way out for a tree no walk can finish.
func TestRefusedPVOnAnUnfinishedWalkThatFits(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.refusedBeforeRestart(t, shrinkReason)
		data := uint64(500_000)
		walks, _ := f.walkingPartly(&data)
		f.syncs(t, 3)
		f.statusOf(t, "pv-0", QuotaStatusApplied, "")
		if got := strings.Count(f.logs.String(), unmeasuredLog); *walks != 1 || got != 1 {
			t.Fatalf("walks %d, warned %d times", *walks, got)
		}
	})
}

// Waiting for its walk, the PV goes on saying why it has no limit.
func TestRefusedPVKeepsItsStatusWhileWaiting(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.refusedBeforeRestart(t, shrinkReason)
		data := uint64(500_000)
		walks, _ := f.walking(&data)
		f.a.usageDeferred, f.a.usagePass = map[string]uint64{"/elsewhere": 1}, 1
		applies := f.applies()
		f.sync(t)
		if f.applies() != applies || *walks != 0 {
			t.Fatalf("limits %q, walks %d", f.limitArgs(applies), *walks)
		}
		f.statusOf(t, "pv-0", QuotaStatusFailed, shrinkReason)
		f.syncs(t, 2)
		f.statusOf(t, "pv-0", QuotaStatusApplied, "")
	})
}

// The first list remembers the refusal through a later reason, and one that
// appears after it (another node, before a fail-over) counts as well.
func TestRefusalOnThePVIsSeenInTheFirstListOrNow(t *testing.T) {
	for name, after := range map[string]struct{ atStart, later string }{
		"overwritten": {shrinkReason, "PolicyUnavailable"},
		"appears":     {"PolicyUnavailable", shrinkReason},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.refusedBeforeRestart(t, after.atStart)
				f.list(t)
				f.says(t, QuotaStatusFailed, after.later)
				data := uint64(1_500_000)
				walks, _ := f.walking(&data)
				if limits, err := f.try(t, "pv-0", false); !errors.Is(err, errUnsafeShrink) || limits != "" || *walks != 1 {
					t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
				}
			})
		})
	}
}

func TestOtherStatusesOfTheFirstListAreNotLookedAt(t *testing.T) {
	for name, status := range map[string]struct{ status, reason string }{
		"none":          {},
		"applied":       {QuotaStatusApplied, ""},
		"other reason":  {QuotaStatusFailed, "EnforcementFailed"},
		"reason, stale": {QuotaStatusApplied, shrinkReason},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.refusedBeforeRestart(t, "")
				f.says(t, status.status, status.reason)
				f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked"); return 0, nil }
				f.sync(t)
				f.statusOf(t, "pv-0", QuotaStatusApplied, "")
			})
		})
	}
}

// A limit in force is never held back by what the status says: one the start-up
// snapshot saw, or, without a snapshot, one the report shows now.
func TestRefusedPVWithALimitInForceIsNotLookedAt(t *testing.T) {
	// Without the snapshot the size is applied as before, here below what the
	// row shows.
	for name, primed := range map[string]bool{"seen at start": true, "no snapshot": false} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.setLimit(t, f.own, 500)
				f.used[f.own] = 100
				if !primed {
					f.setLimit(t, f.own, 2000)
					f.used[f.own] = 1500
				}
				put(t, f.paths[0])
				f.says(t, QuotaStatusFailed, shrinkReason)
				f.restart(t, 0)
				if !primed {
					clear(f.a.priorEnforcedFromDisk)
					clear(f.a.priorUsageFromDisk)
				}
				f.list(t)
				f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked"); return 0, nil }
				if limits, err := f.try(t, "pv-0", false); err != nil || limits != f.own+"=976" {
					t.Fatalf("limits %q, err %v", limits, err)
				}
			})
		})
	}
}

func TestEmptyDirectory(t *testing.T) {
	dir := t.TempDir()
	if !emptyDirectory(dir) {
		t.Fatal("an empty directory is not empty")
	}
	put(t, dir)
	// Not empty, or cannot be read.
	for _, path := range []string{dir, filepath.Join(dir, "data"), filepath.Join(dir, "gone")} {
		if emptyDirectory(path) {
			t.Fatalf("%s is empty", path)
		}
	}
}

// btrfs rows are by path. Without one the directory is walked; a subvolume's row
// says what it holds.
func TestBtrfsNewPVOnData(t *testing.T) {
	for name, row := range map[string]string{"no row": "", "row": "0/257 1500000 1500000 none none pv-0\n"} {
		t.Run(name, func(t *testing.T) {
			base := t.TempDir()
			limited := false
			withFakeRunner(t, &fakeRunner{fn: func(_ string, args ...string) ([]byte, error) {
				limited = limited || len(args) > 1 && args[1] == "limit"
				if len(args) > 1 && args[0] == "qgroup" && args[1] == "show" {
					return []byte(row), nil
				}
				return nil, nil
			}})
			pv, path := brownfieldPV(t, base, "pv-0", 1_000_000, 1)
			pv.UID = "new"
			a := newTestAgentWithDirs(fake.NewSimpleClientset(pv), base, t.TempDir())
			a.fsType, a.quotaPath = quota.FSTypeBtrfs, base
			a.SetProcessAllNFS(true)
			a.noteBoundPaths(nil) // a first list without this PV
			walks := 0
			a.usageWalk = func(context.Context, string) (uint64, error) { walks++; return 1_500_000, nil }
			err := a.ensureQuota(context.Background(), pv, 0)
			want := 1
			if row != "" {
				want = 0
			}
			if !errors.Is(err, errUnsafeShrink) || limited || walks != want {
				t.Fatalf("limited %v, walks %d, err %v (%s)", limited, walks, err, path)
			}
		})
	}
}
