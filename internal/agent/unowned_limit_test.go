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
	"slices"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// A limit that the PV's own entry does not hold, gone from the report, is
// measured (D4, #377), unless another Bound PV is on the directory.

// removeLimit takes a project's limit out of the stubbed kernel.
func (f *ownerFixture) removeLimit(t *testing.T, id string) {
	t.Helper()
	f.setLimit(t, id, 0)
	if f.a.fsType == quota.FSTypeXFS {
		delete(f.state.applied, id)
	}
}

// dropRow leaves the project out of the usage report, as repquota (without -v)
// and xfs_quota do with one that uses nothing, until a limit is set on it. A
// read by ID still shows a limit it has.
func (f *ownerFixture) dropRow(id string) {
	kernel, limited := f.runner.fn, false
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		limited = limited || name == "setquota" && args[1] == id ||
			name == "xfs_quota" && len(args) > 2 && strings.HasPrefix(args[2], "limit ") && strings.HasSuffix(args[2], " "+id)
		out, err := kernel(name, args...)
		if !limited && (name == "repquota" && !slices.Contains(args, "-v") || (name == "xfs_quota" && len(args) > 2 && args[2] == "report -p -b")) {
			lines := slices.DeleteFunc(strings.Split(string(out), "\n"), func(line string) bool { return strings.HasPrefix(line, "#"+id+" ") })
			out = []byte(strings.Join(lines, "\n"))
		}
		return out, err
	}
}

// walking makes every walk find *data bytes, under a clock that stands still,
// and counts them.
func (f *ownerFixture) walking(data *uint64) (walks *int, clock *time.Time) {
	walks = new(int)
	now := time.Now()
	clock = &now
	f.a.usageWalk = func(context.Context, string) (uint64, error) { *walks++; return *data, nil }
	f.a.usageClock = func() time.Time { return *clock }
	return walks, clock
}

// secondPV adds a Bound PV "pv-new" on pv-0's directory asking for size.
func (f *ownerFixture) secondPV(t *testing.T, size int64) {
	t.Helper()
	next := f.pv(t, "pv-0").DeepCopy()
	next.Name, next.UID, next.ResourceVersion = "pv-new", "new", ""
	delete(next.Annotations, AnnotationQuotaStatus)
	if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), next, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	setCapacity(t, f.a, "pv-new", size)
}

func (f *ownerFixture) change(t *testing.T, name string, change func(pv *v1.PersistentVolume)) {
	t.Helper()
	pv := f.pv(t, name)
	change(pv)
	if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// try is one full-sync attempt for the PV; limits is what it set.
func (f *ownerFixture) try(t *testing.T, name string, unknown bool) (limits string, err error) {
	t.Helper()
	applies := f.applies()
	var pa *policyAttempt
	if unknown {
		pa = &policyAttempt{unknown: true}
	}
	_, err = f.a.ensureQuotaMutatedWith(context.Background(), f.pv(t, name), 0, &passUsageSnapshot{}, pa)
	return f.limitArgs(applies), err
}

func underBothPolicies(t *testing.T, test func(t *testing.T, f *ownerFixture, unknown bool)) {
	for _, unknown := range []bool{false, true} {
		t.Run(fmt.Sprintf("unknown=%v", unknown), func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) { test(t, f, unknown) })
		})
	}
}

// oldPVGone leaves a directory to "pv-new" with 1,000,000: pv-0 was applied
// 2,000,000, is deleted or Released, and its row is gone. lifted: its limit too.
func oldPVGone(t *testing.T, f *ownerFixture, old string, recreated, lifted bool) {
	t.Helper()
	f.applied(t, 2_000_000)
	if old == "deleted before a restart" {
		f.restart(t, 0)
	}
	f.secondPV(t, 1_000_000)
	switch old {
	case "Released":
		f.change(t, "pv-0", func(pv *v1.PersistentVolume) { pv.Status.Phase = v1.VolumeReleased })
	default:
		if err := f.client.CoreV1().PersistentVolumes().Delete(context.Background(), "pv-0", metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if lifted {
		f.removeLimit(t, f.own)
	}
	if recreated {
		f.recreate(t)
	}
	f.dropRow(f.own)
}

func TestLimitOfAGonePVIsMeasured(t *testing.T) {
	for _, old := range []string{"deleted", "Released", "deleted before a restart"} {
		for name, c := range map[string]struct {
			recreated, lifted bool
			walks             int
		}{
			"limit in force": {false, false, 1},
			// No limit on the directory: nothing to walk for (D52).
			"limit lifted": {false, true, 0},
			"recreated":    {true, true, 0},
		} {
			t.Run(old+"/"+name, func(t *testing.T) {
				underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) {
					oldPVGone(t, f, old, c.recreated, c.lifted)
					data := uint64(0)
					walks, _ := f.walking(&data)
					limits, err := f.try(t, "pv-new", unknown)
					// pv-new's own project takes the directory over.
					if err != nil || !strings.HasSuffix(limits, "=976") || *walks != c.walks {
						t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
					}
				})
			})
		}
	}
}

// More than the capacity: refused, the refusal kept, and walked again only once
// it is old.
func TestLimitOfAGonePVWithTooMuchData(t *testing.T) {
	underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) {
		oldPVGone(t, f, "deleted", false, false)
		data := uint64(1_500_000)
		walks, clock := f.walking(&data)
		for range 2 {
			if limits, err := f.try(t, "pv-new", unknown); !errors.Is(err, errUnsafeShrink) || limits != "" || *walks != 1 {
				t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
			}
		}
		*clock = clock.Add(remeasureCeiling)
		data = 0
		if limits, err := f.try(t, "pv-new", unknown); err != nil || limits == "" || *walks != 2 {
			t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
		}
	})
}

// Another Bound PV is on the directory: the limit is that volume's, and data
// that fits is no reason to put a smaller one there.
func TestLimitOfALivingPVIsNotReplaced(t *testing.T) {
	const team = "team"
	lose := func(t *testing.T, f *ownerFixture) {
		f.write(t, f.a.projectsFile, "9:/elsewhere\n")
		f.write(t, f.a.projidFile, "x:9\n")
	}
	for name, c := range map[string]struct {
		before, after func(t *testing.T, f *ownerFixture)
		restart       bool
	}{
		"lines intact": {},
		"lines lost":   {after: lose},
		"shared project-name": {before: func(t *testing.T, f *ownerFixture) {
			f.change(t, "pv-0", func(pv *v1.PersistentVolume) { pv.Annotations[AnnotationProjectName] = team })
		}},
		"lines lost, restarted": {after: lose, restart: true},
		"reached by basename": {after: func(t *testing.T, f *ownerFixture) {
			lose(t, f)
			f.change(t, "pv-0", func(pv *v1.PersistentVolume) { pv.Spec.NFS.Path = "/old-export/pv-0" })
		}},
		"being deleted": {after: func(t *testing.T, f *ownerFixture) {
			lose(t, f)
			f.change(t, "pv-0", func(pv *v1.PersistentVolume) {
				pv.DeletionTimestamp, pv.Finalizers = &metav1.Time{Time: time.Now()}, []string{"kubernetes.io/pv-protection"}
			})
		}},
	} {
		t.Run(name, func(t *testing.T) {
			underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) {
				if c.before != nil {
					c.before(t, f)
					f.write(t, f.a.projectsFile, "")
					f.write(t, f.a.projidFile, "")
					delete(f.a.appliedQuotas, f.paths[0])
					f.a.knownProjectIDs = map[uint32]string{}
				}
				setCapacity(t, f.a, "pv-0", 2_000_000)
				f.sync(t)
				id, _, _ := strings.Cut(f.read(t, f.a.projectsFile), ":")
				if c.restart {
					f.restart(t, 0)
				}
				f.secondPV(t, 1_000_000)
				f.removeLimit(t, id)
				if c.after != nil {
					c.after(t, f)
				}
				f.dropRow(id)
				data := uint64(0)
				walks, _ := f.walking(&data)
				projects, projid := f.read(t, f.a.projectsFile), f.read(t, f.a.projidFile)
				for range 2 {
					if limits, err := f.try(t, "pv-new", unknown); err == nil || limits != "" {
						t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
					}
				}
				f.wantFiles(t, projects, projid)
			})
		})
	}
}

// The watch path has no PV list at first: it asks for one, and without one
// applies nothing.
func TestLimitOfAnotherEntryOnTheWatchPath(t *testing.T) {
	for name, c := range map[string]struct {
		living, listFails, applied bool
	}{
		"deleted":            {applied: true},
		"living":             {living: true},
		"PVs cannot be read": {listFails: true},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				oldPVGone(t, f, "deleted", true, true)
				if c.living {
					old := f.pv(t, "pv-new").DeepCopy()
					old.Name, old.UID, old.ResourceVersion = "pv-0", "old", ""
					if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), old, metav1.CreateOptions{}); err != nil {
						t.Fatal(err)
					}
					f.write(t, f.a.projectsFile, "9:/elsewhere\n")
				}
				data := uint64(0)
				f.walking(&data)
				pv := f.pv(t, "pv-new")
				if c.listFails {
					f.client.PrependReactor("list", "persistentvolumes", func(ktesting.Action) (bool, runtime.Object, error) {
						return true, nil, errors.New("forbidden")
					})
				}
				applies := f.applies()
				err := f.a.ensureQuota(context.Background(), pv, 0)
				if (err == nil) != c.applied || (f.applies() != applies) != c.applied {
					t.Fatalf("limits %q, err %v", f.limitArgs(applies), err)
				}
			})
		})
	}
}

// A PV of the same name and another UID is served by its name's entry, which
// is taken as its own: no walk, refused without a row, as before.
func TestLimitOfTheSameNameIsItsOwn(t *testing.T) {
	underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) {
		f.applied(t, 2_000_000)
		f.change(t, "pv-0", func(pv *v1.PersistentVolume) { pv.UID = "second" })
		setCapacity(t, f.a, "pv-0", 1_000_000)
		f.dropRow(f.own)
		if limits, err := f.try(t, "pv-0", unknown); err == nil || limits != "" {
			t.Fatalf("limits %q, err %v", limits, err)
		}
	})
}

// #377: a limit seen at start-up and gone since leaves the directory under
// none, so the smaller capacity is set whatever the data, without a walk,
// whether or not the policy can be read (D52).
func TestStartupLimitSinceRemoved(t *testing.T) {
	for _, tagged := range []bool{true, false} {
		for _, row := range []bool{true, false} {
			for _, data := range []uint64{500_000, 3_000_000} {
				t.Run(fmt.Sprintf("tagged=%v/row=%v/data=%d", tagged, row, data), func(t *testing.T) {
					underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) {
						f.applied(t, 2_000_000)
						f.restart(t, 0)
						// Set to 0, the project keeps its row.
						f.setLimit(t, f.own, 0)
						f.used[f.own] = int64(data / 1024)
						if !tagged {
							delete(f.tags, f.paths[0])
						}
						if !row {
							f.dropRow(f.own)
						}
						setCapacity(t, f.a, "pv-0", 1_024_000)
						walks, _ := f.walking(&data)
						limits, err := f.try(t, "pv-0", unknown)
						if err != nil || limits != f.own+"=1000" || *walks != 0 {
							t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
						}
					})
				})
			}
		}
	}
}

// Refused, then the projects file repaired: the next pass still knows the
// start-up limit, so only data that fits is limited.
func TestRepairBetweenPasses(t *testing.T) {
	for name, later := range map[string]uint64{"data still too large": 3_000_000, "data removed": 500_000} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				const unknown = false
				recreatedByPV(t, f, 2929, 0)
				f.foreignTag(t) // under another project's limit
				data := uint64(3_000_000)
				walks, clock := f.walking(&data)
				if limits, err := f.try(t, "pv-0", unknown); !errors.Is(err, errUnsafeShrink) || limits != "" {
					t.Fatalf("limits %q, err %v", limits, err)
				}
				f.write(t, f.a.projectsFile, f.projects)
				f.write(t, f.a.projidFile, f.projid)
				data = later
				if later < 2_000_000 {
					*clock = clock.Add(remeasureCeiling)
				}
				limits, err := f.try(t, "pv-0", unknown)
				if later > 2_000_000 {
					if !errors.Is(err, errUnsafeShrink) || limits != "" || *walks != 1 {
						t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
					}
				} else if err != nil || limits != f.own+"=1953" || *walks != 2 {
					t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
				}
			})
		})
	}
}

// The same without a limit or usage known from start-up: the data came, or the
// stale line did, after the agent started. The refusal itself shows that the
// data must be looked at.
func TestRepairAfterARefusalWithNothingKnownFromStartup(t *testing.T) {
	for name, c := range map[string]struct {
		later, capacity uint64
		want            string
	}{
		"data still too large":   {3_000_000, 2_000_000, ""},
		"data removed":           {500_000, 2_000_000, "=1953"},
		"grown, still too small": {5_000_000, 4_000_000, ""},
		"grown enough":           {3_000_000, 4_000_000, "=3906"},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				const unknown = false
				recreatedByPV(t, f, 2929, 0)
				f.foreignTag(t) // under another project's limit
				clear(f.a.priorEnforcedFromDisk)
				data := uint64(3_000_000)
				walks, clock := f.walking(&data)
				if limits, err := f.try(t, "pv-0", unknown); !errors.Is(err, errUnsafeShrink) || limits != "" {
					t.Fatalf("limits %q, err %v", limits, err)
				}
				f.write(t, f.a.projectsFile, f.projects)
				f.write(t, f.a.projidFile, f.projid)
				data = c.later
				*clock = clock.Add(remeasureCeiling)
				setCapacity(t, f.a, "pv-0", int64(c.capacity))
				limits, err := f.try(t, "pv-0", unknown)
				if *walks != 2 {
					t.Errorf("walks = %d, want 2", *walks)
				}
				if c.want == "" {
					if !errors.Is(err, errUnsafeShrink) || limits != "" {
						t.Fatalf("limits %q, err %v", limits, err)
					}
				} else if err != nil || limits != f.own+c.want {
					t.Fatalf("limits %q, err %v", limits, err)
				}
			})
		})
	}
}

// The same where start-up knew a limit below the capacity, which makes the
// apply look like a grow, and for a PV created again under the name.
func TestRepairAfterARefusalLooksLikeAGrow(t *testing.T) {
	for name, newUID := range map[string]bool{"same PV": false, "PV created again": true} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				const unknown = false
				recreatedByPV(t, f, 976, 0)
				f.foreignTag(t) // under another project's limit
				data := uint64(3_000_000)
				walks, clock := f.walking(&data)
				if limits, err := f.try(t, "pv-0", unknown); !errors.Is(err, errUnsafeShrink) || limits != "" {
					t.Fatalf("limits %q, err %v", limits, err)
				}
				f.write(t, f.a.projectsFile, f.projects)
				f.write(t, f.a.projidFile, f.projid)
				if newUID {
					pv := f.pv(t, "pv-0")
					pv.UID = "another"
					if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
						t.Fatal(err)
					}
				}
				*clock = clock.Add(remeasureCeiling)
				limits, err := f.try(t, "pv-0", unknown)
				if !errors.Is(err, errUnsafeShrink) || limits != "" || *walks != 2 {
					t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
				}
				data = 500_000
				*clock = clock.Add(remeasureCeiling)
				if limits, err := f.try(t, "pv-0", unknown); err != nil || limits != f.own+"=1953" || *walks != 3 {
					t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
				}
			})
		})
	}
}

// Neither usage seen at start-up nor a refusal left from before makes the limit
// of a living PV one to replace on the strength of a walk.
func TestLimitOfALivingPVDespiteASuspicion(t *testing.T) {
	for name, suspect := range map[string]func(t *testing.T, f *ownerFixture){
		"usage at start-up": func(_ *testing.T, f *ownerFixture) { f.a.priorUsageFromDisk[f.paths[0]] = 1_900_000 },
		"refused before": func(t *testing.T, f *ownerFixture) {
			dir, err := os.Lstat(f.paths[0])
			if err != nil {
				t.Fatal(err)
			}
			f.a.usageRefusals[f.paths[0]] = usageMeasurement{path: f.paths[0], uid: f.pv(t, "pv-0").UID, dir: dir, used: 2900 << 10}
		},
	} {
		for _, recreated := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, recreated=%v", name, recreated), func(t *testing.T) {
				underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) {
					f.applied(t, 2_000_000)
					f.secondPV(t, 1_000_000)
					f.write(t, f.a.projectsFile, "9:/elsewhere\n")
					f.write(t, f.a.projidFile, "x:9\n")
					f.dropRow(f.own)
					if recreated {
						f.recreate(t)
					}
					suspect(t, f)
					data := uint64(100_000)
					walks, _ := f.walking(&data)
					tag := f.tags[f.paths[0]]
					limits, err := f.try(t, "pv-new", unknown)
					if err == nil || limits != "" || *walks != 0 || f.tags[f.paths[0]] != tag {
						t.Fatalf("limits %q, walks %d, ID %d (was %d), err %v", limits, *walks, f.tags[f.paths[0]], tag, err)
					}
				})
			})
		}
	}
}

// Another directory at the path is not judged by the old one's refusal.
func TestRefusalIsOfTheDirectory(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		const unknown = false
		recreatedByPV(t, f, 2929, 0)
		f.foreignTag(t) // under another project's limit
		clear(f.a.priorEnforcedFromDisk)
		data := uint64(3_000_000)
		walks, _ := f.walking(&data)
		if _, err := f.try(t, "pv-0", unknown); !errors.Is(err, errUnsafeShrink) {
			t.Fatal(err)
		}
		f.write(t, f.a.projectsFile, f.projects)
		f.write(t, f.a.projidFile, f.projid)
		// Kept aside, so that its inode number is not used again.
		if err := os.Rename(f.paths[0], f.paths[0]+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(f.paths[0], 0o755); err != nil {
			t.Fatal(err)
		}
		delete(f.tags, f.paths[0])
		if limits, err := f.try(t, "pv-0", unknown); err != nil || limits != f.own+"=1953" || *walks != 1 {
			t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
		}
	})
}

// A volume above its limit at start-up, whose limit is gone since: under an
// unknown policy that limit is not in force. It had one at start-up, so it is
// no first installation, and the size is set without a walk (D52, D53).
func TestUnknownPolicyLimitGoneFromAnOverfullVolume(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.used[f.own] = 2900 // the limit is 976
		f.restart(t, 0)
		data := uint64(2900 << 10)
		walks, _ := f.walking(&data)
		f.removeLimit(t, f.own)
		f.dropRow(f.own)
		setCapacity(t, f.a, "pv-0", 2_000_000)
		limits, err := f.try(t, "pv-0", true)
		if err != nil || limits != f.own+"=1953" || *walks != 0 {
			t.Fatalf("limits %q, walks %d, err %v", limits, *walks, err)
		}
	})
}

// What the walk is not for: a remembered limit on a full volume, and a grow.
func TestKnownLimitNeedsNoWalk(t *testing.T) {
	t.Run("remembered, full", func(t *testing.T) {
		forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
			f.applied(t, 2_000_000)
			f.removeLimit(t, f.own)
			f.used[f.own] = 1956
			f.a.requireReapply(f.paths[0])
			limits, err := f.try(t, "pv-0", true)
			if err != nil || limits != f.reasserted(f.own, 1953) {
				t.Fatalf("limits %q, err %v", limits, err)
			}
		})
	})
	t.Run("grow", func(t *testing.T) {
		underBothPolicies(t, func(t *testing.T, f *ownerFixture, unknown bool) {
			f.applied(t, 2_000_000)
			f.restart(t, 0)
			f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked"); return 0, nil }
			f.removeLimit(t, f.own)
			f.dropRow(f.own)
			setCapacity(t, f.a, "pv-0", 3_000_000)
			if limits, err := f.try(t, "pv-0", unknown); err != nil || limits != f.own+"=2929" {
				t.Fatalf("limits %q, err %v", limits, err)
			}
		})
	})
}

// btrfs: the same rule, with no project files and a qgroup row per subvolume.
func TestBtrfsLimitOfAnotherEntry(t *testing.T) {
	for name, living := range map[string]bool{"deleted": false, "living": true} {
		t.Run(name, func(t *testing.T) {
			runner := &fakeRunner{fn: func(string, ...string) ([]byte, error) { return nil, nil }}
			withFakeRunner(t, runner)
			a, pv, localPath := snapshotFixture(t, 0)
			a.fsType = quota.FSTypeBtrfs
			a.appliedQuotas[localPath] = appliedQuota{enforcedBytes: 4 * mib, pvName: "pv-old"}
			if living {
				other := pv.DeepCopy()
				other.Name, other.ResourceVersion = "pv-old", ""
				other.Status.Phase = v1.VolumeBound
				if _, err := a.client.CoreV1().PersistentVolumes().Create(context.Background(), other, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			err := a.ensureQuota(context.Background(), pv, 0)
			limited := slices.ContainsFunc(runner.callsSnapshot(), func(c fakeCall) bool { return slices.Contains(c.args, "limit") })
			if limited == living || errors.Is(err, errUnsafeShrink) != living {
				t.Fatalf("limited = %v, err = %v", limited, err)
			}
		})
	}
}

// An old refusal does not stop a grow of a limit this PV's entry holds, even of
// a volume that stays above it.
func TestRefusalDoesNotStopAGrowOfTheOwnLimit(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		f.used[f.own] = 2900 // the limit is 976
		dir, err := os.Lstat(f.paths[0])
		if err != nil {
			t.Fatal(err)
		}
		f.a.usageRefusals[f.paths[0]] = usageMeasurement{path: f.paths[0], uid: f.pv(t, "pv-0").UID, dir: dir, used: 2900 << 10, at: time.Now()}
		setCapacity(t, f.a, "pv-0", 2_000_000)
		if limits, err := f.try(t, "pv-0", false); err != nil || limits != f.own+"=1953" {
			t.Fatalf("limits %q, err %v", limits, err)
		}
	})
}
