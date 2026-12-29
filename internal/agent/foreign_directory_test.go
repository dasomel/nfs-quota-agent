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
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"

	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// A directory that carries another project's ID is not moved to a volume
// without a look at its data (D30, #380).

const foreignID = uint32(4242)

// forget leaves pv-0 as a volume this process has never seen, with no lines.
func (f *ownerFixture) forget(t *testing.T) {
	t.Helper()
	f.write(t, f.a.projectsFile, "")
	f.write(t, f.a.projidFile, "")
	delete(f.a.appliedQuotas, f.paths[0])
	delete(f.a.quotaOwners, "pv-0")
	f.a.knownProjectIDs = map[uint32]string{}
}

func (f *ownerFixture) syncs(t *testing.T, n int) {
	t.Helper()
	for range n {
		f.sync(t)
	}
}

func (f *ownerFixture) statusOf(t *testing.T, name, status, reason string) {
	t.Helper()
	got := f.pv(t, name).Annotations
	if got[AnnotationQuotaStatus] != status || got[AnnotationQuotaStatusReason] != reason {
		t.Fatalf("%s: status = %v, want %s %s", name, got, status, reason)
	}
}

// foreignTag gives pv-0's directory another project's ID, with a limit in
// force: without one there is nothing to keep (D52).
func (f *ownerFixture) foreignTag(t *testing.T) {
	t.Helper()
	f.tags[f.paths[0]] = foreignID
	f.setLimit(t, strconv.FormatUint(uint64(foreignID), 10), 8000)
}

// foreign is each way an apply reaches a directory with another ID: the
// projects file gives the path the own line or none, the size is not smaller.
func foreign(t *testing.T, test func(t *testing.T, f *ownerFixture, data *uint64) (size int64)) {
	for name, trigger := range map[string]func(t *testing.T, f *ownerFixture) int64{
		"grow":    func(*testing.T, *ownerFixture) int64 { return 2_000_000 },
		"reapply": func(_ *testing.T, f *ownerFixture) int64 { f.a.requireReapply(f.paths[0]); return 1_000_000 },
		"restart": func(t *testing.T, f *ownerFixture) int64 { f.restart(t, 0); return 1_000_000 },
		"new":     func(t *testing.T, f *ownerFixture) int64 { f.forget(t); return 1_000_000 },
		"grow, no lines": func(t *testing.T, f *ownerFixture) int64 {
			f.write(t, f.a.projectsFile, "")
			f.write(t, f.a.projidFile, "")
			return 2_000_000
		},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				size := trigger(t, f)
				f.foreignTag(t)
				setCapacity(t, f.a, "pv-0", size)
				data := uint64(0)
				test(t, f, &data)
			})
		})
	}
}

func TestForeignDirectoryWithTooMuchData(t *testing.T) {
	foreign(t, func(t *testing.T, f *ownerFixture, data *uint64) int64 {
		*data = 3_000_000
		walks, clock := f.walking(data)
		applies, mutations := f.applies(), f.mutations()
		projects, projid := f.read(t, f.a.projectsFile), f.read(t, f.a.projidFile)
		f.syncs(t, 4)
		err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0)
		if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "project ID 4242") {
			t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
		}
		if f.applies() != applies || f.mutations() != mutations || *walks != 1 || f.tags[f.paths[0]] != foreignID {
			t.Fatalf("limits %q, walks %d, tag %d", f.limitArgs(applies), *walks, f.tags[f.paths[0]])
		}
		f.wantFiles(t, projects, projid)
		f.statusOf(t, "pv-0", QuotaStatusFailed, "UnsafeShrinkRejected")
		if got := strings.Count(f.logs.String(), setAsideLog); got != 1 {
			t.Errorf("warned %d times", got)
		}
		if got := f.events.Count("pv-0", events.QuotaShrinkRejected); got != 1 {
			t.Errorf("events = %d", got)
		}
		*data = 500_000
		*clock = clock.Add(remeasureCeiling)
		f.syncs(t, 2)
		f.statusOf(t, "pv-0", QuotaStatusApplied, "")
		if *walks != 2 {
			t.Fatalf("walks = %d", *walks)
		}
		return 0
	})
}

func TestForeignDirectoryThatFitsIsWalkedOnce(t *testing.T) {
	foreign(t, func(t *testing.T, f *ownerFixture, data *uint64) int64 {
		*data = 500_000
		walks, _ := f.walking(data)
		applies := f.applies()
		f.syncs(t, 1)
		f.statusOf(t, "pv-0", QuotaStatusApplied, "")
		if got := f.limitArgs(applies); !strings.HasPrefix(got, f.own+"=") || *walks != 1 {
			t.Fatalf("limits %q, walks %d", got, *walks)
		}
		applies, mutations, reads := f.applies(), f.mutations(), f.reads
		f.syncs(t, 3)
		if f.applies() != applies || f.mutations() != mutations || f.reads != reads || *walks != 1 {
			t.Fatalf("cached syncs: limits %q, reads %d, walks %d", f.limitArgs(applies), f.reads-reads, *walks)
		}
		return 0
	})
}

func TestForeignDirectoryThatCannotBeWalked(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.foreignTag(t)
		f.a.usageWalk = func(context.Context, string) (uint64, error) { return 0, errors.New("input/output error") }
		applies := f.applies()
		setCapacity(t, f.a, "pv-0", 2_000_000)
		err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0)
		if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "input/output error") || f.applies() != applies {
			t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
		}
	})
}

// Own ID, none, or unreadable: one read at most, no walk.
func TestDirectoryNotKnownForeignIsNotWalked(t *testing.T) {
	for name, change := range map[string]func(f *ownerFixture){
		"own":        func(*ownerFixture) {},
		"none":       func(f *ownerFixture) { delete(f.tags, f.paths[0]) },
		"unreadable": func(f *ownerFixture) { f.tags[f.paths[0]], f.tagErr = foreignID, errors.New("inappropriate ioctl") },
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				change(f)
				reads := f.reads
				f.applied(t, 2_000_000)
				if f.reads != reads+1 {
					t.Fatalf("reads = %d for one apply", f.reads-reads)
				}
			})
		})
	}
}

// The ID this process applied is the volume's, though an apply would now pick
// another: a project that collided at first is gone, and so are the lines.
func TestRecordedIDIsTheVolumesOwn(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		recorded := collided(t, f)
		f.write(t, f.a.projectsFile, "")
		f.write(t, f.a.projidFile, "")
		applies := f.applies()
		setCapacity(t, f.a, "pv-0", 2_000_000)
		f.syncs(t, 1)
		if got := f.limitArgs(applies); got != f.own+"=1953" {
			t.Fatalf("limits %q, recorded %s", got, recorded)
		}
		f.statusOf(t, "pv-0", QuotaStatusApplied, "")
	})
}

// collided applies pv-0 while another project has its hash, then removes it.
func collided(t *testing.T, f *ownerFixture) (recorded string) {
	t.Helper()
	f.forget(t)
	f.write(t, f.a.projidFile, "blocker:"+f.own+"\n")
	delete(f.tags, f.paths[0])
	applies := f.applies()
	setCapacity(t, f.a, "pv-0", 1_000_000)
	f.syncs(t, 1)
	recorded = strconv.FormatUint(uint64(f.tags[f.paths[0]]), 10)
	if recorded == f.own || f.limitArgs(applies) != recorded+"=976" {
		t.Fatalf("limits %q, tag %s", f.limitArgs(applies), recorded)
	}
	_, lines, _ := strings.Cut(f.read(t, f.a.projidFile), "\n")
	f.write(t, f.a.projidFile, lines)
	return recorded
}

// #382, item 1: a remembered limit is restored on the recorded ID too.
func TestRememberedLimitOnTheRecordedID(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		recorded := collided(t, f)
		f.removeLimit(t, recorded)
		f.a.requireReapply(f.paths[0])
		f.a.knownProjectIDs = f.a.loadExistingProjectIDs() // as a sync reads them
		limits, err := f.try(t, "pv-0", true)
		if err != nil || !strings.HasSuffix(limits, "=976") {
			t.Fatalf("limits %q, err %v", limits, err)
		}
	})
}

// The ID is another Bound PV's: refused, without a walk.
func TestForeignDirectoryOfAnotherBoundPV(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, f *ownerFixture){
		"by its name": func(t *testing.T, f *ownerFixture) { f.restart(t, 0) },
		"by its record": func(t *testing.T, f *ownerFixture) {
			f.change(t, "pv-0", func(pv *v1.PersistentVolume) { pv.Annotations[AnnotationProjectName] = "renamed" })
		},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				change(t, f)
				f.write(t, f.a.projectsFile, "")
				f.write(t, f.a.projidFile, "")
				f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked"); return 0, nil }
				f.secondPV(t, 2_000_000)
				f.change(t, "pv-new", func(pv *v1.PersistentVolume) { delete(pv.Annotations, AnnotationProjectName) })
				applies := f.applies()
				_, err := f.try(t, "pv-new", false)
				if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "PV pv-0") || f.applies() != applies {
					t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
				}
				f.statusOf(t, "pv-new", QuotaStatusFailed, "UnsafeShrinkRejected")
			})
		})
	}
}

// A Released PV's directory is taken over after one walk.
func TestForeignDirectoryOfAReleasedPV(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.write(t, f.a.projectsFile, "")
		f.write(t, f.a.projidFile, "")
		f.secondPV(t, 2_000_000)
		f.change(t, "pv-0", func(pv *v1.PersistentVolume) { pv.Status.Phase = v1.VolumeReleased })
		data := uint64(500_000)
		walks, _ := f.walking(&data)
		if limits, err := f.try(t, "pv-new", false); err != nil || !strings.HasSuffix(limits, "=1953") || *walks != 1 {
			t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
		}
	})
}

// XFS inheritance: a new directory under a tagged one carries the parent's ID.
func TestDirectoryThatInheritedAnIDGetsItsLimit(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.forget(t)
		f.write(t, f.a.projectsFile, "4242:"+f.a.nfsBasePath+"/parent\n")
		f.write(t, f.a.projidFile, "pv_parent:4242\n")
		f.foreignTag(t)
		data := uint64(0)
		walks, _ := f.walking(&data)
		f.applied(t, 2_000_000)
		f.syncs(t, 3)
		if *walks != 1 {
			t.Fatalf("walks = %d", *walks)
		}
	})
}

// A deleted PV's lines still there: its row is the directory's (D20), and the
// takeover needs no walk.
func TestForeignDirectoryWithItsRowNeedsNoWalk(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.restoreOlder(t, 0)
		f.tag(t, f.paths[0], f.stale)
		f.used[f.stale] = 800
		f.applied(t, 2_000_000)
	})
}

// Two Bound PVs on a directory that inherited an ID nobody on it has: as
// before, both are applied under one name, and the first only under two.
func TestSharedDirectoryWithAnInheritedID(t *testing.T) {
	for name, project := range map[string]string{"own names": "", "shared name": "team"} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				if project != "" {
					f.change(t, "pv-0", func(pv *v1.PersistentVolume) { pv.Annotations[AnnotationProjectName] = project })
				}
				f.forget(t)
				f.secondPV(t, 1_000_000)
				f.tags[f.paths[0]] = foreignID
				data := uint64(0)
				walks, _ := f.walking(&data)
				applies := f.applies()
				f.syncs(t, 4)
				f.statusOf(t, "pv-0", QuotaStatusApplied, "")
				if project != "" {
					f.statusOf(t, "pv-new", QuotaStatusApplied, "")
				} else {
					err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-new"), 0)
					if !errors.Is(err, quota.ErrProjectConflict) || errors.Is(err, errUnsafeShrink) {
						t.Fatalf("err = %v", err)
					}
				}
				want := 1
				if project != "" {
					want = 2
				}
				if got := len(strings.Fields(f.limitArgs(applies))); got != want || *walks != 1 {
					t.Fatalf("limits %q, walks %d", f.limitArgs(applies), *walks)
				}
			})
		})
	}
}

// A walk left for a later pass is no refusal: no status for a new volume, and a
// PV that says applied is corrected (D13).
func TestForeignDirectoryNotMeasuredYet(t *testing.T) {
	for name, before := range map[string]string{"new": "", "applied": QuotaStatusApplied} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				if before == "" {
					f.change(t, "pv-0", func(pv *v1.PersistentVolume) { delete(pv.Annotations, AnnotationQuotaStatus) })
				}
				f.foreignTag(t)
				setCapacity(t, f.a, "pv-0", 2_000_000)
				f.a.usageDeferred = map[string]uint64{"/elsewhere": 0} // queued ahead
				applies := f.applies()
				_, err := f.try(t, "pv-0", false)
				if !errors.Is(err, errNotMeasuredYet) || strings.Contains(err.Error(), "failed") {
					t.Fatalf("err = %v", err)
				}
				if f.applies() != applies || f.events.Count("pv-0", events.QuotaShrinkRejected) != 0 {
					t.Fatalf("limits %q", f.limitArgs(applies))
				}
				want := ""
				if before != "" {
					want = QuotaStatusFailed
				}
				if got := f.pv(t, "pv-0").Annotations[AnnotationQuotaStatus]; got != want {
					t.Fatalf("status = %q, want %q", got, want)
				}
			})
		})
	}
}

// A mapping file that cannot be read says nothing about a conflict: nothing is
// walked or applied.
func TestForeignDirectoryWithAnUnreadableMapping(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.tags[f.paths[0]] = foreignID
		setCapacity(t, f.a, "pv-0", 2_000_000)
		if err := os.Remove(f.a.projectsFile); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(f.a.projectsFile, 0o755); err != nil {
			t.Fatal(err)
		}
		applies, audited := f.applies(), len(readAuditEntries(t, f.auditPath))
		err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0)
		if err == nil || errors.Is(err, errUnsafeShrink) || f.applies() != applies {
			t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
		}
		// Reported as the failed apply it is.
		f.statusOf(t, "pv-0", QuotaStatusFailed, "EnforcementFailed")
		if got := f.events.Count("pv-0", events.QuotaApplyFailed); got != 1 {
			t.Errorf("events = %d", got)
		}
		if got := len(readAuditEntries(t, f.auditPath)); got != audited+1 {
			t.Errorf("audit entries = %d", got-audited)
		}
	})
}

// A PV that leaves a shared project name does not take the directory from the
// one still applied with it, though the ID was its own. One that keeps the name
// gets its remembered limit back beside that one.
func TestRenamedPVDoesNotTakeASharedDirectory(t *testing.T) {
	for _, c := range []struct{ unknown, renamed bool }{{false, true}, {true, true}, {true, false}} {
		t.Run(fmt.Sprintf("unknown=%v/renamed=%v", c.unknown, c.renamed), func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				id := sharing(t, f, "team", 2_048_000, 2_048_000)
				f.syncs(t, 2)
				// Another path's lines, so that the report hides nothing.
				f.write(t, f.a.projectsFile, "9:/elsewhere\n")
				f.write(t, f.a.projidFile, "x:9\n")
				if c.renamed {
					f.change(t, "pv-0", func(pv *v1.PersistentVolume) { delete(pv.Annotations, AnnotationProjectName) })
				}
				if c.unknown {
					f.removeLimit(t, id)
					f.a.appliedQuotas[f.paths[0]] = appliedQuota{enforcedBytes: 2_048_000, pvName: "pv-0", reapply: true}
				}
				applies, tag := f.applies(), f.tags[f.paths[0]]
				_, err := f.try(t, "pv-0", c.unknown)
				if !c.renamed {
					if err != nil || f.limitArgs(applies) != id+"=2000" {
						t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
					}
					return
				}
				if err == nil || f.applies() != applies || f.tags[f.paths[0]] != tag {
					t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
				}
				if !c.unknown && (!errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "PV pv-new")) {
					t.Fatalf("err = %v", err)
				}
			})
		})
	}
}
