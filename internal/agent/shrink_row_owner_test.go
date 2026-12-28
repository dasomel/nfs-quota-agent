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
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/quotapolicy"
)

const (
	setAsideLog = "Refusing quota apply: current usage is unsafe or unknown"
	bothAbove   = "only with a size above both the limit in force and what the directory holds (du -s)"
)

// ownerFixture is a mappedFixture whose report has a Used column per project
// and whose directories are tagged by the project commands, as the kernel's
// are.
type ownerFixture struct {
	*mappedFixture
	used   map[string]int64 // project ID -> used KiB
	reads  int              // kernel reads of a directory's project ID
	events *events.Fake
	own    string // the volume's project ID
	stale  string // the project ID of a deleted PV, "pv_old"
}

func newOwnerFixture(t *testing.T, fsType string) *ownerFixture {
	t.Helper()
	f := &ownerFixture{mappedFixture: newMappedFixture(t, fsType, 1), used: map[string]int64{}, events: events.NewFake(30 * time.Second)}
	f.own = f.projectID(t)
	f.stale = strconv.FormatUint(uint64(f.a.hashProjectName("pv_old")), 10)
	f.a.SetEventRecorder(f.events)
	f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked"); return 0, nil }
	t.Cleanup(quota.SetProjectIDReaderForTesting(func(path string) (uint32, error) {
		f.reads++
		return f.tags[path], f.tagErr
	}))
	kernel := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		out, err := kernel(name, args...)
		switch {
		case name == "chattr": // -R +P -p <id> <path>
			f.tag(t, args[len(args)-1], args[len(args)-2])
		case name == "xfs_quota" && len(args) > 2 && strings.HasPrefix(args[2], "project -s "):
			fields := strings.Fields(args[2])
			f.tag(t, f.paths[0], fields[len(fields)-1])
		case name == "repquota", name == "xfs_quota" && len(args) > 2 && strings.HasPrefix(args[2], "report"):
			return f.withUsage(string(out)), err
		}
		return out, err
	}
	return f
}

func (f *ownerFixture) tag(t *testing.T, path, id string) {
	n, err := strconv.ParseUint(id, 10, 32)
	if err != nil {
		t.Errorf("tag %s with %q: %v", path, id, err)
	}
	f.tags[path] = uint32(n)
}

// withUsage puts f.used into the report's Used column.
func (f *ownerFixture) withUsage(report string) []byte {
	column := 2 // repquota: #id -- used soft hard
	if f.a.fsType == quota.FSTypeXFS {
		column = 1
	}
	lines := strings.Split(report, "\n")
	for i, line := range lines {
		fields := strings.Fields(line)
		if len(fields) <= column || !strings.HasPrefix(fields[0], "#") {
			continue
		}
		if used, ok := f.used[fields[0][1:]]; ok {
			fields[column] = strconv.FormatInt(used, 10)
			lines[i] = strings.Join(fields, " ")
		}
	}
	return []byte(strings.Join(lines, "\n"))
}

// restoreOlder puts back a projects file that gives the path to a deleted PV,
// whose limit the kernel still holds and whose usage is low. The volume holds
// ownKiB.
func (f *ownerFixture) restoreOlder(t *testing.T, ownKiB int64) {
	t.Helper()
	var err error
	if f.a.fsType == quota.FSTypeXFS {
		_, err = f.runner.Run("xfs_quota", "-x", "-c", "limit -p bhard=976k "+f.stale, "/")
	} else {
		_, err = f.runner.Run("setquota", "-P", f.stale, "0", "976", "0", "0", "/")
	}
	if err != nil {
		t.Fatal(err)
	}
	f.used[f.stale], f.used[f.own] = 0, ownKiB
	staleMapping(t, f.a, f.paths[0])
}

// recreate removes the directory and makes it again: it carries no project,
// and the old project's row shows nothing.
func (f *ownerFixture) recreate(t *testing.T) {
	t.Helper()
	if err := os.Remove(f.paths[0]); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.paths[0], 0o755); err != nil {
		t.Fatal(err)
	}
	delete(f.tags, f.paths[0])
	f.used[f.own] = 0
}

// refused asks for size twice and wants nothing applied, one warning, one
// Event and every part of want in the error.
func (f *ownerFixture) refused(t *testing.T, size int64, want ...string) {
	t.Helper()
	applies, mutations := f.applies(), f.mutations()
	projects, projid := f.read(t, f.a.projectsFile), f.read(t, f.a.projidFile)
	setCapacity(t, f.a, "pv-0", size)
	f.sync(t)
	f.sync(t)
	err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0)
	if !errors.Is(err, errUnsafeShrink) {
		t.Fatalf("err = %v, want a refused shrink; limits %q", err, f.limitArgs(applies))
	}
	for _, part := range want {
		if !strings.Contains(err.Error(), part) {
			t.Errorf("err = %v, want %q in it", err, part)
		}
	}
	if f.applies() != applies || f.mutations() != mutations {
		t.Fatalf("limits set: %q", f.limitArgs(applies))
	}
	f.wantFiles(t, projects, projid)
	f.wantStatus(t, QuotaStatusFailed, "UnsafeShrinkRejected")
	if got := strings.Count(f.logs.String(), setAsideLog); got != 1 {
		t.Errorf("warned %d times:\n%s", got, f.logs.String())
	}
	if got := f.events.Count("pv-0", events.QuotaShrinkRejected); got != 1 {
		t.Errorf("events = %d", got)
	}
	entries := readAuditEntries(t, f.auditPath)
	if last := entries[len(entries)-1]; !strings.Contains(last.Error, err.Error()) {
		t.Errorf("audit error = %q", last.Error)
	}
}

// limitArgs is the limit commands after the first skip.
func (f *ownerFixture) limitArgs(skip int) string {
	var limits []string
	for _, c := range f.runner.callsSnapshot() {
		if c.name == "setquota" {
			limits = append(limits, c.args[1]+"="+c.args[3])
		}
		if c.name == "xfs_quota" && len(c.args) > 2 && strings.HasPrefix(c.args[2], "limit ") {
			fields := strings.Fields(c.args[2])
			limits = append(limits, fields[len(fields)-1]+"="+strings.TrimSuffix(strings.TrimPrefix(fields[2], "bhard="), "k"))
		}
	}
	return strings.Join(limits[skip:], " ")
}

// applied asks for size and wants only that limit set, on the volume's ID.
func (f *ownerFixture) applied(t *testing.T, size int64) {
	t.Helper()
	applies := f.applies()
	setCapacity(t, f.a, "pv-0", size)
	f.sync(t)
	if got, want := f.limitArgs(applies), fmt.Sprintf("%s=%d", f.own, size/1024); got != want {
		t.Fatalf("limits = %q, want %q", got, want)
	}
	f.wantStatus(t, QuotaStatusApplied, "")
}

func forXFSAndExt4(t *testing.T, test func(t *testing.T, f *ownerFixture)) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		t.Run(fsType, func(t *testing.T) { test(t, newOwnerFixture(t, fsType)) })
	}
}

// An older projects file restored: the row is a deleted PV's.
func TestShrinkOnTheRowOfAStaleMapping(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.restoreOlder(t, 800)
		f.refused(t, 500_000, "project ID "+f.stale+" and the directory carries project ID "+f.own)
	})
}

// The directory removed and created again: the row is not its usage, and the
// new directory is under no limit, so it gets the smaller one (D52).
func TestShrinkOnTheRowOfARecreatedDirectory(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.recreate(t)
		f.applied(t, 500_000)
	})
}

func TestShrinkOnARowNotKnownToBeTheDirectorys(t *testing.T) {
	cases := map[string]struct {
		change func(t *testing.T, f *ownerFixture)
		want   string
	}{
		"another tag": {func(t *testing.T, f *ownerFixture) { f.foreignTag(t) },
			"carries project ID 4242"},
		"tag unreadable": {func(_ *testing.T, f *ownerFixture) { f.tagErr = errors.New("inappropriate ioctl") },
			"could not be read (inappropriate ioctl)"},
		// Which of the two rows the report ends with is not known.
		"two projects on the path": {func(t *testing.T, f *ownerFixture) {
			f.write(t, f.a.projectsFile, f.projects+"4343:"+f.paths[0]+"\n")
		}, "project ID 4343 or "},
		"two projects, the other first": {func(t *testing.T, f *ownerFixture) {
			f.write(t, f.a.projectsFile, "4343:"+f.paths[0]+"\n"+f.projects)
		}, "project ID 4343 or "},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				c.change(t, f)
				f.refused(t, 500_000, c.want)
			})
		})
	}
}

// A symbolic link at the path is refused before the guard asks about it.
func TestShrinkOfASymlinkedDirectory(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		applies := f.applies()
		if err := os.Rename(f.paths[0], f.paths[0]+".real"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(f.paths[0]+".real", f.paths[0]); err != nil {
			t.Fatal(err)
		}
		setCapacity(t, f.a, "pv-0", 500_000)
		f.sync(t)
		if f.applies() != applies || f.reads != 0 {
			t.Fatalf("limits %q, reads %d", f.limitArgs(applies), f.reads)
		}
		f.wantStatus(t, QuotaStatusFailed, "UnsafePath")
	})
}

// The shrink guard asks the kernel for the directory's project where a row
// would approve, and where it would refuse (D52); an apply asks once (D30).
func TestRowOwnerIsAskedOnlyToApprove(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.applied(t, 2_000_000) // grow
		f.sync(t)               // unchanged
		if f.reads != 1 {
			t.Fatalf("reads = %d on a grow and an unchanged size", f.reads)
		}
		f.used[f.own] = 800
		f.refused(t, 500_000, "below current usage 800.0 KiB")
		if f.reads != 4 {
			t.Fatalf("reads = %d, want one more for each of three refusals", f.reads)
		}
	})
}

// A row that exactly fits approves only with the directory's ID.
func TestShrinkToTheUsageChecksTheOwner(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.used[f.own] = 488
		f.foreignTag(t)
		f.refused(t, 500_000, "carries project ID 4242")
		f.tags[f.paths[0]] = 0
		f.tag(t, f.paths[0], f.own)
		f.applied(t, 500_000)
	})
}

func TestShrinkWithoutARowDoesNotAskTheOwner(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.write(t, f.a.projectsFile, "")
		setCapacity(t, f.a, "pv-0", 500_000)
		err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0)
		// One read, to see that the limit refused over is in force (D52).
		if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "no row in the quota report") || f.reads != 1 {
			t.Fatalf("err = %v, reads = %d", err, f.reads)
		}
	})
}

// After the stale lines are removed the full sync writes the volume's back,
// and the request is judged by the kernel's figure.
func TestStaleMappingRepairThenShrink(t *testing.T) {
	repair := func(t *testing.T, f *ownerFixture, ownKiB int64) {
		f.restoreOlder(t, ownKiB)
		f.refused(t, 500_000, "remove the projects file lines that are not this directory's", bothAbove)
		f.write(t, f.a.projectsFile, "")
	}
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		repair(t, f, 100)
		f.applied(t, 500_000)
	})
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		repair(t, f, 800)
		applies := f.applies()
		f.sync(t)
		f.sync(t)
		err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0)
		if err == nil || !strings.Contains(err.Error(), "below current usage 800.0 KiB") || f.applies() != applies {
			t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
		}
	})
}

// A larger size takes the stale mapping over, as without the check.
func TestStaleMappingTakenOverByAGrow(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.restoreOlder(t, 800)
		f.refused(t, 500_000)
		f.a.usageWalk = func(context.Context, string) (uint64, error) { return 800 * 1024, nil }
		f.applied(t, 2_000_000)
		if got := f.read(t, f.a.projectsFile); got != f.projects {
			t.Fatalf("projects = %q, want %q", got, f.projects)
		}
	})
}

// A larger size applies again and tags the directory, so a later shrink is
// judged by its own usage.
func TestRecreatedDirectoryGrowThenShrink(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.recreate(t)
		f.applied(t, 2_000_000)
		f.applied(t, 500_000)
	})
}

// restart is a fresh agent over the same disk and cluster.
func (f *ownerFixture) restart(t *testing.T, walk uint64) {
	t.Helper()
	old := f.a
	f.a = newTestAgentWithDirs(f.client, old.nfsBasePath, t.TempDir())
	f.a.fsType = old.fsType
	f.a.SetProcessAllNFS(true)
	f.a.SetEventRecorder(f.events)
	f.a.usageWalk = func(context.Context, string) (uint64, error) { return walk, nil }
	t.Cleanup(quota.SetProjectIDReaderForTesting(func(path string) (uint32, error) { return f.tags[path], f.tagErr }))
	f.a.primeAppliedQuotasFromDiskOnce()
}

// After a restart a set-aside row leaves a shrink to the walk, as no row does.
func TestRestartMeasuresADirectoryWhoseRowIsSetAside(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, f *ownerFixture){
		"stale mapping": func(t *testing.T, f *ownerFixture) { f.restoreOlder(t, 800) },
		"recreated":     func(t *testing.T, f *ownerFixture) { f.recreate(t) },
	} {
		t.Run(name+"/too large", func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				change(t, f)
				applies := f.applies()
				f.restart(t, 800*1024)
				// The recreated directory is under no limit (D52).
				if f.tags[f.paths[0]] == 0 {
					f.applied(t, 500_000)
					return
				}
				setCapacity(t, f.a, "pv-0", 500_000)
				f.sync(t)
				if f.applies() != applies {
					t.Fatalf("limits set: %q", f.limitArgs(applies))
				}
				f.wantStatus(t, QuotaStatusFailed, "UnsafeShrinkRejected")
			})
		})
		t.Run(name+"/fits", func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				change(t, f)
				f.restart(t, 100*1024)
				f.applied(t, 500_000)
			})
		})
	}
}

// After a restart with an older projects file the agent knows only the deleted
// PV's limit, so a size above that is no shrink to it. The takeover that then
// clears the path must not trust the deleted PV's row either.
func TestTakeoverMeasuresADirectoryWhoseRowIsSetAside(t *testing.T) {
	const asked = 1_200_000 // above the stale 976 KiB, below the 2 MB in force
	for name, c := range map[string]struct {
		heldKiB int
		tagged  bool // false: recreated, it carries no project
		fits    bool
	}{
		"too large": {1500, true, false},
		// No limit on the recreated directory to keep (D52).
		// No limit on the recreated directory to keep (D52).
		"too large, recreated": {1500, false, true},
		"fits":                 {100, true, true},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.applied(t, 2_000_000)
				f.restoreOlder(t, int64(c.heldKiB))
				if !c.tagged {
					f.tags[f.paths[0]], f.used[f.own] = 0, 0
				}
				if err := os.WriteFile(filepath.Join(f.paths[0], "data"), bytes.Repeat([]byte{1}, c.heldKiB<<10), 0o644); err != nil {
					t.Fatal(err)
				}
				applies, projects := f.applies(), f.read(t, f.a.projectsFile)
				f.restart(t, uint64(c.heldKiB)<<10)
				if c.fits {
					f.applied(t, asked)
					return
				}
				setCapacity(t, f.a, "pv-0", asked)
				f.sync(t)
				if f.applies() != applies {
					t.Fatalf("limits set: %q", f.limitArgs(applies))
				}
				if got := f.read(t, f.a.projectsFile); got != projects {
					t.Fatalf("projects = %q, want %q", got, projects)
				}
				f.wantStatus(t, QuotaStatusFailed, "UnsafeShrinkRejected")
			})
		})
	}
}

// A row that shows too much refuses, whosever it is.
func TestTakeoverRefusedByAnyRow(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.applied(t, 2_000_000)
		f.restoreOlder(t, 1500)
		f.used[f.stale] = 1500
		applies := f.applies()
		f.restart(t, 0)
		setCapacity(t, f.a, "pv-0", 1_200_000)
		f.sync(t)
		if f.applies() != applies {
			t.Fatalf("limits set: %q", f.limitArgs(applies))
		}
	})
}

// A brownfield claim is not approved by another project's row either: it is
// measured.
func TestBrownfieldClaimWithARow(t *testing.T) {
	brownfield := func(t *testing.T, f *ownerFixture, walk uint64) int {
		f.a.appliedQuotas = map[string]appliedQuota{}
		f.a.priorUsageFromDisk[f.paths[0]] = 800 * 1024
		f.a.usageWalk = func(context.Context, string) (uint64, error) { return walk, nil }
		setCapacity(t, f.a, "pv-0", 500_000)
		applies := f.applies()
		f.sync(t)
		return applies
	}
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.restoreOlder(t, 800)
		applies := brownfield(t, f, 800*1024)
		if f.applies() != applies {
			t.Fatalf("limits set: %q", f.limitArgs(applies))
		}
		f.wantStatus(t, QuotaStatusFailed, "UnsafeShrinkRejected")
	})
	// Its own row approves without a walk.
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.used[f.own] = 100
		f.a.appliedQuotas = map[string]appliedQuota{}
		f.a.priorUsageFromDisk[f.paths[0]] = 800 * 1024
		f.applied(t, 500_000)
	})
}

func TestShrinkByPolicyOnARecreatedDirectory(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi+oneGi/2))
	h.sync(t)
	t.Cleanup(quota.SetProjectIDReaderForTesting(func(string) (uint32, error) { return 0, nil }))
	policies := h.dyn.Resource(quotapolicy.GroupVersionResource).Namespace("default")
	p, err := policies.Get(context.Background(), "cap", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	p.Object["spec"].(map[string]any)["maxQuota"] = "1Gi"
	if _, err := policies.Update(context.Background(), p, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.sync(t)
	// The recreated directory is under no limit, so the policy's is set (D52).
	h.want(t, oneGi, QuotaStatusApplied, "")
}

// btrfs rows are by path, and no directory has a project ID.
func TestBtrfsShrinkDoesNotAskTheOwner(t *testing.T) {
	base := t.TempDir()
	path := filepath.Join(base, "pv-0")
	limit := "1000000"
	withFakeRunner(t, &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		if name == "btrfs" && len(args) > 2 && args[1] == "limit" {
			limit = args[2]
		}
		if name == "btrfs" && len(args) > 1 && args[1] == "show" && args[0] == "qgroup" {
			return []byte(fmt.Sprintf("0/257 16384 16384 %s none pv-0\n", limit)), nil
		}
		return nil, nil
	}})
	pv, _ := brownfieldPV(t, base, "pv-0", 500_000, 0)
	a := newTestAgentWithDirs(fake.NewSimpleClientset(pv), base, t.TempDir())
	a.fsType, a.quotaPath = quota.FSTypeBtrfs, base
	a.SetProcessAllNFS(true)
	a.appliedQuotas[path] = appliedQuota{enforcedBytes: 1_000_000, pvName: "pv-0"}
	t.Cleanup(quota.SetProjectIDReaderForTesting(func(string) (uint32, error) {
		t.Error("asked for a project ID")
		return 0, nil
	}))
	if err := a.ensureQuota(context.Background(), pv, 0); err != nil {
		t.Fatal(err)
	}
	if limit != "500000" {
		t.Fatalf("limit = %s", limit)
	}
}

// Lines for other paths say nothing about this one.
func TestShrinkBesideOtherVolumesLines(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.write(t, f.a.projectsFile, f.projects+"4343:"+f.paths[0]+"-other\n")
		f.applied(t, 500_000)
	})
}

// A projects file that can no longer be read gives the row to nobody.
func TestRowNotOfDirectoryWithoutAProjectsFile(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.projectsFile = t.TempDir()
	if got := a.rowNotOfDirectory("/x"); !strings.Contains(got, "projects file cannot be read") {
		t.Fatalf("got %q", got)
	}
}

// The advice fits the case: an untagged directory has no line to remove, and a
// second line stops every apply until it is removed.
func TestSetAsideRowAdvice(t *testing.T) {
	const repair = "remove the projects file lines that are not this directory's"
	cases := map[string]struct {
		change        func(t *testing.T, f *ownerFixture)
		repair, apply bool
	}{
		"untagged":  {func(t *testing.T, f *ownerFixture) { f.recreate(t) }, false, true},
		"one other": {func(t *testing.T, f *ownerFixture) { f.restoreOlder(t, 800) }, true, true},
		"second line": {func(t *testing.T, f *ownerFixture) {
			f.write(t, f.a.projectsFile, f.projects+"4343:"+f.paths[0]+"\n")
		}, true, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newOwnerFixture(t, quota.FSTypeXFS)
			c.change(t, f)
			got := f.a.rowNotOfDirectory(f.paths[0])
			if strings.Contains(got, repair) != c.repair || strings.Contains(got, bothAbove) != c.apply {
				t.Fatalf("advice = %q", got)
			}
		})
	}
}

// staleTakeover is an agent restarted over an older projects file, the volume
// holding 1500 KiB, asked for a size that is no shrink to the agent.
func staleTakeover(t *testing.T, f *ownerFixture, walk func() (uint64, error)) (applies int, walks *int) {
	t.Helper()
	f.applied(t, 2_000_000)
	f.restoreOlder(t, 1500)
	applies = f.applies()
	f.restart(t, 0)
	walks = new(int)
	f.a.usageWalk = func(context.Context, string) (uint64, error) {
		*walks++
		if !f.a.mu.TryLock() {
			t.Error("walked under mu")
		} else {
			f.a.mu.Unlock()
		}
		return walk()
	}
	setCapacity(t, f.a, "pv-0", 1_200_000)
	return applies, walks
}

// A refused takeover walks once per reuse window, without mu.
func TestRefusedTakeoverWalksOncePerWindow(t *testing.T) {
	for name, walk := range map[string]func() (uint64, error){
		"too large": func() (uint64, error) { return 1500 << 10, nil },
		"failed":    func() (uint64, error) { return 0, context.DeadlineExceeded },
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				now := time.Now()
				applies, walks := staleTakeover(t, f, walk)
				f.a.usageClock = func() time.Time { return now }
				for range 3 {
					f.sync(t)
				}
				if *walks != 1 || f.applies() != applies {
					t.Fatalf("walks = %d, limits %q", *walks, f.limitArgs(applies))
				}
				f.wantStatus(t, QuotaStatusFailed, "UnsafeShrinkRejected")
				now = now.Add(remeasureCeiling)
				f.sync(t)
				if *walks != 2 {
					t.Fatalf("walks after the window = %d", *walks)
				}
			})
		})
	}
}

// With the pass's walk time spent the takeover waits, which is no refusal.
func TestTakeoverWaitsForWalkTime(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		applies, walks := staleTakeover(t, f, func() (uint64, error) { return 100 << 10, nil })
		ensure := func() error {
			_, err := f.a.ensureQuotaMutatedWith(context.Background(), f.pv(t, "pv-0"), 0,
				&passUsageSnapshot{walked: f.a.usageWalkLimit()}, nil)
			return err
		}
		annotations := func() string { return fmt.Sprint(f.pv(t, "pv-0").Annotations) }
		pv := f.pv(t, "pv-0")
		delete(pv.Annotations, AnnotationQuotaStatus)
		if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		before, audited := annotations(), len(readAuditEntries(t, f.auditPath))
		if err := ensure(); !errors.Is(err, errNotMeasuredYet) {
			t.Fatalf("err = %v", err)
		}
		if *walks != 0 || f.applies() != applies || annotations() != before ||
			len(readAuditEntries(t, f.auditPath)) != audited || f.events.Count("pv-0", events.QuotaApplyFailed) != 0 {
			t.Fatalf("walks %d, limits %q, status %s", *walks, f.limitArgs(applies), annotations())
		}
		pv = f.pv(t, "pv-0")
		pv.Annotations[AnnotationQuotaStatus] = QuotaStatusApplied
		if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := ensure(); !errors.Is(err, errNotMeasuredYet) {
			t.Fatalf("err = %v", err)
		}
		f.wantStatus(t, QuotaStatusFailed, "UnsafeShrinkRejected")
		f.sync(t)
		if *walks != 1 || f.applies() == applies {
			t.Fatalf("walks %d, limits %q", *walks, f.limitArgs(applies))
		}
	})
}

// A row that exactly fits counts only for the directory's own project.
func TestTakeoverOnARowThatExactlyFits(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		applies, _ := staleTakeover(t, f, func() (uint64, error) { return 1500 << 10, nil })
		f.used[f.stale] = 1_200_000 / 1024
		f.sync(t)
		if f.applies() != applies {
			t.Fatalf("limits set: %q", f.limitArgs(applies))
		}
	})
}

// The claim also names another path: under the volume's own project name.
func TestTakeoverWithASecondClaimPath(t *testing.T) {
	cases := map[string]struct {
		there       bool
		limited     bool  // the claimed directory is under another project's limit
		otherUsed   int64 // KiB in the row of the other path, -1 for no row
		taken       bool
		wantRefusal string
	}{
		"gone":           {false, false, -1, true, ""},
		"there, no row":  {true, true, -1, false, "UnsafeShrinkRejected"},
		"row too large":  {false, false, 1500, false, "UnsafeShrinkRejected"},
		"row of its own": {true, false, 100, true, ""},
		// No limit on the claimed directory or on the project: the other
		// path loses nothing (D52).
		"there, no row, no limit": {true, false, -1, true, ""},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				other := f.paths[0] + "-old"
				applies, walks := staleTakeover(t, f, func() (uint64, error) { return 100 << 10, nil })
				projects := f.stale + ":" + f.paths[0] + "\n" + f.own + ":" + other + "\n"
				f.write(t, f.a.projectsFile, projects)
				f.write(t, f.a.projidFile, f.read(t, f.a.projidFile)+f.projid)
				if c.there {
					if err := os.Mkdir(other, 0o755); err != nil {
						t.Fatal(err)
					}
					f.tags[other] = f.tags[f.paths[0]]
				}
				if c.limited {
					f.foreignTag(t)
					applies = f.applies()
				}
				// The own ID's row is the other path's now.
				if c.otherUsed >= 0 {
					f.used[f.own] = c.otherUsed
				} else if f.a.fsType == quota.FSTypeXFS {
					delete(f.state.applied, f.own)
				} else {
					kernel := f.runner.fn
					f.runner.fn = func(n string, args ...string) ([]byte, error) {
						out, err := kernel(n, args...)
						if n == "repquota" {
							lines := strings.Split(string(out), "\n")
							out = []byte(strings.Join(slices.DeleteFunc(lines, func(l string) bool {
								return strings.HasPrefix(l, "#"+f.own+" ")
							}), "\n"))
						}
						return out, err
					}
				}
				f.sync(t)
				if got := f.applies() != applies; got != c.taken {
					t.Fatalf("taken over = %v, want %v: %s", got, c.taken, f.logs.String())
				}
				if !c.taken {
					f.wantStatus(t, QuotaStatusFailed, c.wantRefusal)
					if *walks != 0 {
						t.Fatalf("walks = %d for a takeover refused elsewhere", *walks)
					}
				}
			})
		})
	}
}

// Under an unknown policy the limit in the report is applied again only if it
// can be the directory's.
func TestUnknownPolicyWithAnotherProjectsLimit(t *testing.T) {
	for name, c := range map[string]struct {
		tag      func(f *ownerFixture)
		withheld bool
	}{
		"own tag, stale row": {func(*ownerFixture) {}, true},
		"untagged":           {func(f *ownerFixture) { delete(f.tags, f.paths[0]) }, false},
		"tag unreadable":     {func(f *ownerFixture) { f.tagErr = errors.New("inappropriate ioctl") }, true},
		"tag of the row":     {func(f *ownerFixture) { f.tag(t, f.paths[0], f.stale) }, false},
		"own tag, own line too": {func(f *ownerFixture) {
			f.write(t, f.a.projectsFile, f.read(t, f.a.projectsFile)+f.own+":"+f.paths[0]+"\n")
		}, true},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.applied(t, 2_000_000)
				f.restoreOlder(t, 1500)
				applies := f.applies()
				f.restart(t, 0)
				c.tag(f)
				_, err := f.a.ensureQuotaMutatedWith(context.Background(), f.pv(t, "pv-0"), 0,
					&passUsageSnapshot{}, &policyAttempt{unknown: true})
				// Not withheld, the reassert runs into the stale mapping.
				reasserted := !errors.Is(err, errPolicyUnavailable) || f.applies() != applies
				if reasserted == c.withheld {
					t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
				}
			})
		})
	}
}

// The row of another project that has no limit does not show that the
// directory has none: its own may be below the capacity.
func TestUnknownPolicyWithAnotherProjectWithoutLimit(t *testing.T) {
	for name, c := range map[string]struct {
		change   func(t *testing.T, f *ownerFixture)
		withheld bool
	}{
		"own tag, stale row": {func(*testing.T, *ownerFixture) {}, true},
		"own tag, no line":   {func(t *testing.T, f *ownerFixture) { f.write(t, f.a.projectsFile, "") }, true},
		"untagged":           {func(_ *testing.T, f *ownerFixture) { delete(f.tags, f.paths[0]) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.applied(t, 2_000_000)
				f.restoreOlder(t, 1500)
				var err error
				if f.a.fsType == quota.FSTypeXFS {
					_, err = f.runner.Run("xfs_quota", "-x", "-c", "limit -p bhard=0k "+f.stale, "/")
				} else {
					_, err = f.runner.Run("setquota", "-P", f.stale, "0", "0", "0", "0", "/")
				}
				if err != nil {
					t.Fatal(err)
				}
				f.restart(t, 0)
				c.change(t, f)
				setCapacity(t, f.a, "pv-0", 4_000_000)
				applies := f.applies()
				_, err = f.a.ensureQuotaMutatedWith(context.Background(), f.pv(t, "pv-0"), 0,
					&passUsageSnapshot{}, &policyAttempt{unknown: true})
				if got := errors.Is(err, errPolicyUnavailable); got != c.withheld {
					t.Fatalf("withheld = %v, want %v: %v, limits %q", got, c.withheld, err, f.limitArgs(applies))
				}
				if c.withheld && f.applies() != applies {
					t.Fatalf("limits set: %q", f.limitArgs(applies))
				}
			})
		})
	}
}

// unknownAttempt is one attempt for pv-0 while its policy cannot be read.
func (f *ownerFixture) unknownAttempt(t *testing.T, snap *passUsageSnapshot) error {
	t.Helper()
	_, err := f.a.ensureQuotaMutatedWith(context.Background(), f.pv(t, "pv-0"), 0, snap, &policyAttempt{unknown: true})
	return err
}

// setLimit sets a project's limit in the stubbed kernel, 0 for none.
func (f *ownerFixture) setLimit(t *testing.T, id string, kib int64) {
	t.Helper()
	var err error
	if f.a.fsType == quota.FSTypeXFS {
		_, err = f.runner.Run("xfs_quota", "-x", "-c", fmt.Sprintf("limit -p bhard=%dk %s", kib, id), "/")
	} else {
		_, err = f.runner.Run("setquota", "-P", id, "0", strconv.FormatInt(kib, 10), "0", "0", "/")
	}
	if err != nil {
		t.Fatal(err)
	}
}

// reasserted is the limit command that sets again what the filesystem holds of
// kib KiB: XFS holds whole 4 KiB blocks, rounded up.
func (f *ownerFixture) reasserted(id string, kib int64) string {
	if f.a.fsType == quota.FSTypeXFS {
		kib = (kib + 3) / 4 * 4
	}
	return fmt.Sprintf("%s=%d", id, kib)
}

// Ways for a directory to give no project ID to go by.
var noTag = map[string]func(f *ownerFixture){
	"untagged":       func(f *ownerFixture) { delete(f.tags, f.paths[0]) },
	"tag unreadable": func(f *ownerFixture) { f.tagErr = errors.New("inappropriate ioctl") },
}

// Without an ID on the directory the volume's own line, or none, is enough: a
// new volume still gets its capacity.
func TestUnknownPolicyWithoutATagAndNoOtherProject(t *testing.T) {
	for tagName, untag := range noTag {
		t.Run(tagName+"/own line", func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.applied(t, 2_000_000)
				f.restart(t, 0)
				untag(f)
				setCapacity(t, f.a, "pv-0", 3_000_000)
				applies := f.applies()
				if err := f.unknownAttempt(t, &passUsageSnapshot{}); !errors.Is(err, errPolicyUnavailable) {
					t.Fatal(err)
				}
				if got, want := f.limitArgs(applies), f.reasserted(f.own, 1953); got != want {
					t.Fatalf("limits = %q, want %q", got, want)
				}
			})
		})
		t.Run(tagName+"/no line", func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.setLimit(t, f.own, 0)
				f.write(t, f.a.projectsFile, "")
				f.write(t, f.a.projidFile, "")
				f.restart(t, 0)
				untag(f)
				setCapacity(t, f.a, "pv-0", 2_048_000)
				applies := f.applies()
				if err := f.unknownAttempt(t, &passUsageSnapshot{}); err != nil {
					t.Fatal(err)
				}
				if got, want := f.limitArgs(applies), f.own+"=2000"; got != want {
					t.Fatalf("limits = %q, want %q", got, want)
				}
			})
		})
	}
}

// The volume's own ID is the one an apply would use, past a collision: its
// line is re-applied, and the hashed ID's limit is another project's.
func TestUnknownPolicyWithACollidingProjectID(t *testing.T) {
	for name, ownLine := range map[string]bool{"line of the next ID": true, "line of the hashed ID": false} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				hashed, err := strconv.ParseUint(f.own, 10, 32)
				if err != nil {
					t.Fatal(err)
				}
				next := strconv.FormatUint(hashed+1, 10)
				project := f.a.getProjectName(f.pv(t, "pv-0"))
				f.restart(t, 0)
				delete(f.tags, f.paths[0])
				listed, projid := f.own, "other:"+f.own+"\n"
				f.setLimit(t, f.own, 976)
				if ownLine {
					listed, projid = next, projid+project+":"+next+"\n"
					f.setLimit(t, next, 1953)
				}
				f.write(t, f.a.projectsFile, listed+":"+f.paths[0]+"\n")
				f.write(t, f.a.projidFile, projid)
				f.a.knownProjectIDs = f.a.loadExistingProjectIDs()
				setCapacity(t, f.a, "pv-0", 3_000_000)
				applies := f.applies()
				err = f.unknownAttempt(t, &passUsageSnapshot{})
				if ownLine {
					if !errors.Is(err, errPolicyUnavailable) {
						t.Fatalf("err = %v", err)
					}
					if got, want := f.limitArgs(applies), f.reasserted(next, 1953); got != want {
						t.Fatalf("limits = %q, want %q", got, want)
					}
					return
				}
				// "other" is nothing this agent derived: not taken over.
				if !errors.Is(err, quota.ErrProjectConflict) || f.applies() != applies {
					t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
				}
			})
		})
	}
}

// The limit is judged by the lines the report was placed with: repairing the
// file later in the same pass does not make the limit read earlier right.
func TestUnknownPolicyWithAFileRepairedDuringThePass(t *testing.T) {
	cases := map[string]func(f *ownerFixture){"own tag": func(*ownerFixture) {}, "tag unreadable": noTag["tag unreadable"]}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.applied(t, 2_000_000)
				projects, projid := f.read(t, f.a.projectsFile), f.read(t, f.a.projidFile)
				f.restoreOlder(t, 1500)
				f.restart(t, 0)
				change(f)
				snap := &passUsageSnapshot{}
				f.a.liveLimit(f.paths[0], snap)
				f.write(t, f.a.projectsFile, projects)
				f.write(t, f.a.projidFile, projid)
				applies := f.applies()
				if err := f.unknownAttempt(t, snap); !errors.Is(err, errPolicyUnavailable) || f.applies() != applies {
					t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
				}
				// The next pass reads the repaired file.
				if err := f.unknownAttempt(t, &passUsageSnapshot{}); err != nil {
					t.Fatal(err)
				}
				if got, want := f.limitArgs(applies), f.reasserted(f.own, 1953); got != want {
					t.Fatalf("limits = %q, want %q", got, want)
				}
				f.wantStatus(t, QuotaStatusApplied, "")
			})
		})
	}
}

// Once the policy can be read, the capacity applies despite the stale lines.
func TestUnknownPolicyWithholdingEndsWithAReadablePolicy(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.applied(t, 2_000_000)
		f.restoreOlder(t, 800)
		f.restart(t, 800*1024)
		if err := f.unknownAttempt(t, &passUsageSnapshot{}); !errors.Is(err, errPolicyUnavailable) {
			t.Fatalf("err = %v", err)
		}
		f.applied(t, 2_000_000)
	})
}

func TestUnknownPolicyWithAnUnreadableProjectsFile(t *testing.T) {
	cases := map[string]func(f *ownerFixture){"own tag": func(*ownerFixture) {}}
	for name, untag := range noTag {
		cases[name] = untag
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.applied(t, 2_000_000)
				f.setLimit(t, f.own, 0)
				f.restart(t, 0)
				change(f)
				if err := os.Remove(f.a.projectsFile); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(f.a.projectsFile, 0o755); err != nil {
					t.Fatal(err)
				}
				applies := f.applies()
				if err := f.unknownAttempt(t, &passUsageSnapshot{}); !errors.Is(err, errPolicyUnavailable) || f.applies() != applies {
					t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
				}
			})
		})
	}
}

// The warning and the error say what is wrong with the projects file, once per
// episode, and again when an unreadable policy turns out to need a repair.
func TestUnknownPolicyNamesTheProjectsFile(t *testing.T) {
	const warning = "governing policy is unknown"
	for name, c := range map[string]struct {
		change  func(f *ownerFixture)
		carries func(f *ownerFixture) string
	}{
		"own tag": {func(*ownerFixture) {}, func(f *ownerFixture) string { return "carries project ID " + f.own }},
		"tag unreadable": {noTag["tag unreadable"], func(*ownerFixture) string {
			return "cannot be read (inappropriate ioctl)"
		}},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.applied(t, 2_000_000)
				warnings := func() int { return strings.Count(f.logs.String(), warning) }
				before := warnings()

				// Only the policy: a size this process knows to differ.
				setCapacity(t, f.a, "pv-0", 3_000_000)
				policyOnly := f.unknownAttempt(t, &passUsageSnapshot{})
				if !errors.Is(policyOnly, errPolicyUnavailable) || strings.Contains(policyOnly.Error(), "projects file") {
					t.Fatalf("err = %v", policyOnly)
				}
				if got := warnings() - before; got != 1 {
					t.Fatalf("warned %d times", got)
				}

				f.restoreOlder(t, 1500)
				f.a.requireReapply(f.paths[0])
				c.change(f)
				projects, projid := f.read(t, f.a.projectsFile), f.read(t, f.a.projidFile)
				first := f.unknownAttempt(t, &passUsageSnapshot{})
				second := f.unknownAttempt(t, &passUsageSnapshot{})
				if !errors.Is(first, errPolicyUnavailable) || second == nil || first.Error() != second.Error() {
					t.Fatalf("errs = %v / %v", first, second)
				}
				parts := []string{"projects file", "project ID " + f.stale, c.carries(f), "repair"}
				for _, part := range parts {
					if !strings.Contains(first.Error(), part) {
						t.Errorf("err = %v, want %q in it", first, part)
					}
					if !strings.Contains(f.logs.String(), part) {
						t.Errorf("log lacks %q:\n%s", part, f.logs.String())
					}
				}
				if got := warnings() - before; got != 2 {
					t.Fatalf("warned %d times:\n%s", got, f.logs.String())
				}
				f.wantStatus(t, QuotaStatusFailed, "PolicyUnavailable")
				f.wantFiles(t, projects, projid)
			})
		})
	}
}

// A limit this process applied, gone from disk, comes back even where the
// directory's ID cannot be read, or is the volume's own: it is not judged by the
// report.
func TestUnknownPolicyRestoresARememberedLimitDespiteStaleLines(t *testing.T) {
	t.Run("own tag", func(t *testing.T) {
		restoresDespiteStaleLines(t, func(*ownerFixture) {})
	})
	t.Run("tag unreadable", func(t *testing.T) {
		restoresDespiteStaleLines(t, noTag["tag unreadable"])
	})
}

func restoresDespiteStaleLines(t *testing.T, tag func(*ownerFixture)) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.applied(t, 2_000_000)
		f.restoreOlder(t, 1500)
		f.setLimit(t, f.stale, 0)
		f.setLimit(t, f.own, 0)
		f.a.requireReapply(f.paths[0])
		tag(f)
		applies := f.applies()
		if err := f.unknownAttempt(t, &passUsageSnapshot{}); err != nil {
			t.Fatal(err)
		}
		if got, want := f.limitArgs(applies), f.reasserted(f.own, 1953); got != want {
			t.Fatalf("limits = %q, want %q", got, want)
		}
	})
}

// recreatedByPV is a directory made again on a stable path, still listed under a
// deleted PV's project whose limit is staleKiB (0 for none), after a restart.
// It holds data bytes; the capacity is 2,000,000.
func recreatedByPV(t *testing.T, f *ownerFixture, staleKiB int64, data uint64) {
	t.Helper()
	f.applied(t, 2_000_000)
	f.restoreOlder(t, 0)
	f.setLimit(t, f.stale, staleKiB)
	f.setLimit(t, f.own, 0)
	f.recreate(t)
	f.restart(t, data)
}

// outcome is what one attempt did, comparable between fixtures.
type outcome struct {
	limits, status, reason, projects, projid, err string
}

func (f *ownerFixture) outcomeOf(t *testing.T, unknown bool) outcome {
	t.Helper()
	return f.outcomeWith(t, unknown, &passUsageSnapshot{})
}

// outcomeWith is outcomeOf in a pass that has snap.
func (f *ownerFixture) outcomeWith(t *testing.T, unknown bool, snap *passUsageSnapshot) outcome {
	t.Helper()
	applies := f.applies()
	var pa *policyAttempt
	if unknown {
		pa = &policyAttempt{unknown: true}
	}
	_, err := f.a.ensureQuotaMutatedWith(context.Background(), f.pv(t, "pv-0"), 0, snap, pa)
	annotations := f.pv(t, "pv-0").Annotations
	relative := func(s string) string { return strings.ReplaceAll(s, f.a.nfsBasePath, "<base>") }
	o := outcome{limits: f.limitArgs(applies), status: annotations[AnnotationQuotaStatus], reason: annotations[AnnotationQuotaStatusReason],
		projects: relative(f.read(t, f.a.projectsFile)), projid: f.read(t, f.a.projidFile)}
	if err != nil {
		// The times in a measurement differ from run to run.
		o.err = regexp.MustCompile(`measured at [^)]*`).ReplaceAllString(relative(err.Error()), "measured")
	}
	return o
}

// A directory without a project has no limit to keep: with the policy unknown
// the capacity goes the way it does with a readable one, whatever the directory
// holds (D52), and the stale row's limit is never set.
func TestUnknownPolicyOnARecreatedDirectory(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		for _, staleKiB := range []int64{976, 0, 2929} {
			for _, data := range []uint64{500_000, 1_100_000, 3_000_000} {
				for _, oldPV := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/stale=%d/data=%d/old PV=%v", fsType, staleKiB, data, oldPV), func(t *testing.T) {
						var got [2]outcome
						var own, stale string
						for i, unknown := range []bool{false, true} {
							t.Run(fmt.Sprintf("unknown=%v", unknown), func(t *testing.T) {
								f := newOwnerFixture(t, fsType)
								own, stale = f.own, f.stale
								recreatedByPV(t, f, staleKiB, data)
								if oldPV {
									old := f.pv(t, "pv-0").DeepCopy()
									old.Name, old.UID, old.ResourceVersion = "pv_old", "old", ""
									if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), old, metav1.CreateOptions{}); err != nil {
										t.Fatal(err)
									}
								}
								got[i] = f.outcomeOf(t, unknown)
							})
						}
						if got[0] != got[1] {
							t.Fatalf("readable policy: %+v\nunknown policy:  %+v", got[0], got[1])
						}
						want := ""
						if !oldPV {
							want = own + "=1953"
						}
						if got[1].limits != want {
							t.Fatalf("limits = %q, want %q: %+v", got[1].limits, want, got[1])
						}
						taken := !strings.Contains(got[1].projects, stale+":")
						if taken != (want != "") {
							t.Fatalf("taken over = %v: %q", taken, got[1].projects)
						}
					})
				}
			}
		}
	}
}

// After the takeover nothing more happens, and a readable policy's size applies.
func TestUnknownPolicyIsQuietAfterTheTakeover(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		recreatedByPV(t, f, 976, 500_000)
		if err := f.unknownAttempt(t, &passUsageSnapshot{}); err != nil {
			t.Fatal(err)
		}
		f.wantStatus(t, QuotaStatusApplied, "")
		applies, mutations, logs := f.applies(), f.mutations(), f.logs.Len()
		if err := f.unknownAttempt(t, &passUsageSnapshot{}); err != nil {
			t.Fatal(err)
		}
		if f.applies() != applies || f.mutations() != mutations || f.logs.Len() != logs {
			t.Fatalf("not quiet: %q\n%s", f.limitArgs(applies), f.logs.String()[logs:])
		}
		if _, err := f.a.ensureQuotaMutatedWith(context.Background(), f.pv(t, "pv-0"), 4_096_000, &passUsageSnapshot{}, nil); err != nil {
			t.Fatal(err)
		}
		if got, want := f.limitArgs(applies), f.own+"=4000"; got != want {
			t.Fatalf("limits = %q, want %q", got, want)
		}
	})
}

// rememberedOnARecreatedDirectory is a directory made again, still listed under
// a deleted PV's project, whose limit this process applied for the PV. It holds
// data bytes and the walks are counted.
func rememberedOnARecreatedDirectory(t *testing.T, f *ownerFixture, staleKiB int64, data uint64) (walks *int) {
	t.Helper()
	f.applied(t, 2_000_000)
	f.restoreOlder(t, 0)
	f.setLimit(t, f.stale, staleKiB)
	f.setLimit(t, f.own, 0)
	f.recreate(t)
	f.a.requireReapply(f.paths[0])
	walks = new(int)
	f.a.usageWalk = func(context.Context, string) (uint64, error) { *walks++; return data, nil }
	now := time.Now()
	f.a.usageClock = func() time.Time { return now }
	return walks
}

// A limit this process applied for the PV is restored, not the capacity. The
// directory has none in force, so nothing is walked (D52).
func TestUnknownPolicyPrefersARememberedLimitOverTheCapacity(t *testing.T) {
	for _, staleKiB := range []int64{976, 0} {
		t.Run(fmt.Sprint(staleKiB), func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				walks := rememberedOnARecreatedDirectory(t, f, staleKiB, 500_000)
				setCapacity(t, f.a, "pv-0", 3_000_000)
				applies := f.applies()
				if err := f.unknownAttempt(t, &passUsageSnapshot{}); !errors.Is(err, errPolicyUnavailable) {
					t.Fatal(err)
				}
				if got, want := f.limitArgs(applies), f.reasserted(f.own, 1953); got != want {
					t.Fatalf("limits = %q, want %q", got, want)
				}
				f.wantStatus(t, QuotaStatusFailed, "PolicyUnavailable")
				if projects := f.read(t, f.a.projectsFile); strings.Contains(projects, f.stale+":") || *walks != 0 {
					t.Fatalf("walks %d, projects %q", *walks, projects)
				}
			})
		})
	}
}

// More data than the remembered limit, on a directory under no limit: it is
// restored all the same, as a readable policy that asks for that size has it
// set, and stays in force (D52).
func TestUnknownPolicyRestoresARememberedLimitBelowTheData(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		for _, staleKiB := range []int64{976, 0} {
			t.Run(fmt.Sprintf("%s/stale=%d", fsType, staleKiB), func(t *testing.T) {
				var got [2]outcome
				for i, unknown := range []bool{false, true} {
					t.Run(fmt.Sprintf("unknown=%v", unknown), func(t *testing.T) {
						f := newOwnerFixture(t, fsType)
						walks := rememberedOnARecreatedDirectory(t, f, staleKiB, 2_500_000)
						got[i] = f.outcomeOf(t, unknown)
						mutations := f.mutations()
						again := f.outcomeOf(t, unknown)
						want := f.own + "=1953"
						if unknown {
							want = f.reasserted(f.own, 1953) // XFS holds whole blocks
						}
						if f.mutations() != mutations || got[i].limits != want || again.limits != "" || *walks != 0 {
							t.Fatalf("walks %d: %+v then %+v", *walks, got[i], again)
						}
						f.wantStatus(t, QuotaStatusApplied, "")
					})
				}
				got[0].limits, got[1].limits = "", ""
				if got[0] != got[1] {
					t.Fatalf("readable policy: %+v\nunknown policy:  %+v", got[0], got[1])
				}
			})
		}
	}
}

// The volume's own line beside another's: without a tag the found limit may be
// either's, so it is not applied again. Unreadable, nothing is.
func TestUnknownPolicyWithTheOwnLineAndAnother(t *testing.T) {
	for name, c := range map[string]struct {
		change   func(f *ownerFixture)
		withheld bool
	}{
		"untagged":       {noTag["untagged"], false},
		"tag unreadable": {noTag["tag unreadable"], true},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.applied(t, 2_000_000)
				own := f.read(t, f.a.projectsFile)
				projid := f.read(t, f.a.projidFile)
				f.restoreOlder(t, 1500)
				f.write(t, f.a.projectsFile, f.read(t, f.a.projectsFile)+own)
				f.write(t, f.a.projidFile, f.read(t, f.a.projidFile)+projid)
				f.restart(t, 0)
				c.change(f)
				setCapacity(t, f.a, "pv-0", 3_000_000)
				applies := f.applies()
				err := f.unknownAttempt(t, &passUsageSnapshot{})
				want := f.own + "=2929"
				if c.withheld {
					want = ""
				}
				if got := errors.Is(err, errPolicyUnavailable); got != c.withheld || f.limitArgs(applies) != want {
					t.Fatalf("err = %v, limits %q, want %q", err, f.limitArgs(applies), want)
				}
			})
		})
	}
}

// The file repaired after the report was read leaves no conflict, hence no
// takeover check: the limit of the stale row, known since start-up, has the
// shrink guard ask, and the directory is under no limit (D52).
func TestUnknownPolicyOnARecreatedDirectoryRepairedDuringThePass(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		t.Run(fsType, func(t *testing.T) {
			var got [2]outcome
			for i, unknown := range []bool{false, true} {
				t.Run(fmt.Sprintf("unknown=%v", unknown), func(t *testing.T) {
					f := newOwnerFixture(t, fsType)
					recreatedByPV(t, f, 2929, 3_000_000)
					walks := 0
					f.a.usageWalk = func(context.Context, string) (uint64, error) { walks++; return 3_000_000, nil }
					snap := &passUsageSnapshot{}
					if unknown {
						f.a.liveLimit(f.paths[0], snap)
					}
					f.write(t, f.a.projectsFile, f.projects)
					f.write(t, f.a.projidFile, f.projid)
					got[i] = f.outcomeWith(t, unknown, snap)
					if got[i].limits != f.own+"=1953" || got[i].status != QuotaStatusApplied || walks != 0 {
						t.Fatalf("walks %d: %+v", walks, got[i])
					}
				})
			}
			if got[0] != got[1] {
				t.Fatalf("readable policy: %+v\nunknown policy:  %+v", got[0], got[1])
			}
		})
	}
}

// The directory carries another project's ID and the file gives the path this
// volume's line, or none: there is nothing to repair, and saying so would have
// the operator add the directory's ID.
func TestUnknownPolicyWithADirectoryOfAnotherProject(t *testing.T) {
	const warning = "governing policy is unknown"
	for name, ownLine := range map[string]bool{"own line": true, "no line": false} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.applied(t, 2_000_000)
				warnings := func() int { return strings.Count(f.logs.String(), warning) }
				before := warnings()
				setCapacity(t, f.a, "pv-0", 3_000_000)
				if err := f.unknownAttempt(t, &passUsageSnapshot{}); !errors.Is(err, errPolicyUnavailable) {
					t.Fatalf("err = %v", err)
				}

				// Not this PV's entry: a limit it remembers would be restored.
				f.a.appliedQuotas[f.paths[0]] = appliedQuota{enforcedBytes: 1 << 20, pvName: "predecessor", reapply: true}
				f.tag(t, f.paths[0], f.stale)
				f.setLimit(t, f.stale, 976) // another project's limit in force
				if !ownLine {
					// Another path's line: with both files empty the report
					// could place nothing, which is refused earlier.
					f.write(t, f.a.projectsFile, "9:/elsewhere\n")
				}
				applies := f.applies()
				first := f.unknownAttempt(t, &passUsageSnapshot{})
				second := f.unknownAttempt(t, &passUsageSnapshot{})
				if !errors.Is(first, errPolicyUnavailable) || second == nil || first.Error() != second.Error() || f.applies() != applies {
					t.Fatalf("errs = %v / %v, limits %q", first, second, f.limitArgs(applies))
				}
				for _, part := range []string{"carries project ID " + f.stale, f.own, "once the policy can be read the size is handled as usual"} {
					if !strings.Contains(first.Error(), part) || !strings.Contains(f.logs.String(), part) {
						t.Errorf("err = %v, want %q in it and in the log", first, part)
					}
				}
				if strings.Contains(first.Error(), "repair") {
					t.Errorf("err = %v, want no repair advice", first)
				}
				if got := warnings() - before; got != 2 {
					t.Fatalf("warned %d times:\n%s", got, f.logs.String())
				}

				// A file that does need repair is warned about once more, and
				// going back to the directory alone is not.
				projects := f.read(t, f.a.projectsFile)
				f.write(t, f.a.projectsFile, projects+"7:"+f.paths[0]+"\n")
				if err := f.unknownAttempt(t, &passUsageSnapshot{}); err == nil || !strings.Contains(err.Error(), "repair the projects file") {
					t.Fatalf("err = %v", err)
				}
				f.write(t, f.a.projectsFile, projects)
				f.unknownAttempt(t, &passUsageSnapshot{})
				if got := warnings() - before; got != 3 {
					t.Fatalf("warned %d times:\n%s", got, f.logs.String())
				}
			})
		})
	}
}

// Looking the volume's ID up for a volume that is then refused neither logs a
// collision nor reserves an ID.
func TestUnknownPolicyRefusalLeavesProjectIDsAlone(t *testing.T) {
	for name, collide := range map[string]bool{"free": false, "hashed ID taken": true} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.applied(t, 2_000_000)
				f.restoreOlder(t, 1500)
				f.restart(t, 0)
				noTag["tag unreadable"](f)
				known := map[uint32]string{}
				if collide {
					id, err := strconv.ParseUint(f.own, 10, 32)
					if err != nil {
						t.Fatal(err)
					}
					known[uint32(id)] = "other"
				}
				f.a.knownProjectIDs = maps.Clone(known)
				logged := f.logs.Len()
				if err := f.unknownAttempt(t, &passUsageSnapshot{}); !errors.Is(err, errPolicyUnavailable) {
					t.Fatalf("err = %v", err)
				}
				if !maps.Equal(f.a.knownProjectIDs, known) {
					t.Errorf("known IDs = %v, want %v", f.a.knownProjectIDs, known)
				}
				if log := f.logs.String()[logged:]; strings.Contains(log, "collision") {
					t.Errorf("log = %s", log)
				}
			})
		})
	}
}

func TestLookupProjectIDMatchesGenerate(t *testing.T) {
	const project = "pv_new"
	a := &QuotaAgent{}
	hashed := a.hashProjectName(project)
	full := map[uint32]string{}
	for i := range uint32(maxProjectIDProbe) {
		full[hashed+i] = "other"
	}
	logs := &bytes.Buffer{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	for name, known := range map[string]map[uint32]string{
		"free":     {},
		"its own":  {hashed: project},
		"two back": {hashed: "other", hashed + 1: "another"},
		"full":     full,
	} {
		t.Run(name, func(t *testing.T) {
			logs.Reset()
			a.knownProjectIDs = maps.Clone(known)
			looked, lookErr := a.lookupProjectID(project, nil)
			if !maps.Equal(a.knownProjectIDs, known) {
				t.Errorf("reserved: %v", a.knownProjectIDs)
			}
			id, err := a.generateProjectID(project)
			if looked != id || (lookErr == nil) != (err == nil) {
				t.Errorf("lookup = %d, %v; generate = %d, %v", looked, lookErr, id, err)
			}
			// Only an ID handed out is reserved, and each one passed over is
			// said once, by the generate.
			if err != nil && !maps.Equal(a.knownProjectIDs, known) {
				t.Errorf("reserved without an ID: %d entries", len(a.knownProjectIDs))
			}
			passed := 0
			for i := range uint32(maxProjectIDProbe) {
				if owner, taken := known[hashed+i]; taken && owner != project {
					passed++
				}
			}
			if got := strings.Count(logs.String(), "Project ID collision detected"); got != passed {
				t.Errorf("logged %d collisions, want %d", got, passed)
			}
		})
	}
}

// The directory's own ID with no line for the path is not another project's:
// the file lost the line.
func TestUnknownPolicyWithItsOwnDirectoryAndNoLine(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.applied(t, 2_000_000)
		f.restart(t, 0)
		f.write(t, f.a.projectsFile, "9:/elsewhere\n")
		err := f.unknownAttempt(t, &passUsageSnapshot{})
		if !errors.Is(err, errPolicyUnavailable) || !strings.Contains(err.Error(), "repair the projects file") {
			t.Fatalf("err = %v", err)
		}
	})
}

// The same repair with a stale limit below the capacity, which is no shrink:
// the usage seen at start-up still has the data looked at. Stricter than with a
// readable policy, which takes the stale limit for one in force.
func TestUnknownPolicyOnARecreatedDirectoryWithStaleUsageAboveTheCapacity(t *testing.T) {
	for name, c := range map[string]struct {
		data   uint64
		refuse bool
	}{"data too large": {3_000_000, true}, "data fits": {500_000, false}} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				recreatedByPV(t, f, 976, c.data)
				f.used[f.stale] = 2900
				f.restart(t, c.data)
				walks := 0
				f.a.usageWalk = func(context.Context, string) (uint64, error) { walks++; return c.data, nil }
				snap := &passUsageSnapshot{}
				f.a.liveLimit(f.paths[0], snap)
				f.write(t, f.a.projectsFile, f.projects)
				f.write(t, f.a.projidFile, f.projid)
				got := f.outcomeWith(t, true, snap)
				want, reason := f.own+"=1953", ""
				if c.refuse {
					want, reason = "", "UnsafeShrinkRejected"
				}
				if got.limits != want || got.reason != reason || walks != 1 {
					t.Fatalf("walks %d: %+v", walks, got)
				}
			})
		})
	}
}

// A limit this process remembers was set on this volume's project. A directory
// the kernel says carries another one is not under it, whatever the file says:
// setting it again would move that project's files to this volume's, without a
// look at the data.
func TestUnknownPolicyKeepsARememberedLimitOffAnotherProjectsDirectory(t *testing.T) {
	for name, lines := range map[string]func(f *ownerFixture) string{
		"no line":              func(*ownerFixture) string { return "8:/elsewhere\n" },
		"own line":             func(f *ownerFixture) string { return f.own + ":" + f.paths[0] + "\n" },
		"the directory's line": func(f *ownerFixture) string { return f.stale + ":" + f.paths[0] + "\n" },
		"both lines": func(f *ownerFixture) string {
			return f.own + ":" + f.paths[0] + "\n" + f.stale + ":" + f.paths[0] + "\n"
		},
		"a third line": func(f *ownerFixture) string { return "7:" + f.paths[0] + "\n" },
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				f.applied(t, 2_000_000)
				// A deleted PV's project, which a takeover would retire, and
				// more data than the remembered limit.
				f.restoreOlder(t, 2900)
				f.used[f.stale] = 2900
				// And its limit in force. With only the directory's line the
				// report would give that limit to the path, so there it has
				// none, and the remembered one is restored (D52).
				if name == "the directory's line" {
					f.setLimit(t, f.stale, 0)
				} else {
					f.setLimit(t, f.stale, 976)
				}
				f.setLimit(t, f.own, 0)
				f.a.requireReapply(f.paths[0])
				f.tag(t, f.paths[0], f.stale)
				f.write(t, f.a.projectsFile, lines(f))
				entry := f.a.appliedQuotas[f.paths[0]]
				applies, mutations := f.applies(), f.mutations()
				projects, projid := f.read(t, f.a.projectsFile), f.read(t, f.a.projidFile)

				if name == "the directory's line" {
					err := f.unknownAttempt(t, &passUsageSnapshot{})
					if got, want := f.limitArgs(applies), f.reasserted(f.own, 1953); got != want {
						t.Fatalf("limits %q, want %q, err %v", got, want, err)
					}
					return
				}
				for range 2 {
					if err := f.unknownAttempt(t, &passUsageSnapshot{}); !errors.Is(err, errPolicyUnavailable) || !strings.Contains(err.Error(), "carries project ID "+f.stale) {
						t.Errorf("err = %v, want the policy unavailable and the directory's ID named; limits %q", err, f.limitArgs(applies))
					} else if got, want := strings.Contains(err.Error(), "repair the projects file"), name == "both lines" || name == "a third line"; got != want {
						t.Errorf("err = %v, repair advised = %v, want %v", err, got, want)
					}
				}
				if f.applies() != applies || f.mutations() != mutations || strconv.FormatUint(uint64(f.tags[f.paths[0]]), 10) != f.stale {
					t.Fatalf("limits %q, mutations %d, directory's ID %d", f.limitArgs(applies), f.mutations()-mutations, f.tags[f.paths[0]])
				}
				f.wantFiles(t, projects, projid)
				f.wantStatus(t, QuotaStatusFailed, "PolicyUnavailable")
				if got := f.a.appliedQuotas[f.paths[0]]; got.enforcedBytes != entry.enforcedBytes || got.pvName != entry.pvName || !got.reapply {
					t.Errorf("entry = %+v, was %+v", got, entry)
				}
			})
		})
	}
}
