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
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/quotapolicy"
)

// Two Bound PVs on one directory with one project name set one limit (D31,
// #381): the larger one stays.

const (
	larger  = int64(3_072_000) // 3000 KiB
	lesser  = int64(1_025_024) // 1001 KiB
	refusal = "PV %s on the same directory has the same project name"
)

// sharing gives pv-0 and pv-new the directory and, if named, the project name,
// neither applied yet. It returns the team's project ID.
func sharing(t *testing.T, f *ownerFixture, name string, first, second int64) (id string) {
	t.Helper()
	if name != "" {
		f.change(t, "pv-0", func(pv *v1.PersistentVolume) { pv.Annotations[AnnotationProjectName] = name })
	}
	f.forget(t)
	delete(f.tags, f.paths[0])
	setCapacity(t, f.a, "pv-0", first)
	f.secondPV(t, second)
	return fmt.Sprint(f.a.hashProjectName(name))
}

// converged wants four syncs to set exactly limits, then nothing more, the
// first PV applied and the second refused for it.
func converged(t *testing.T, f *ownerFixture, limits, applied, refused string) {
	t.Helper()
	applies := f.applies()
	for range 4 {
		f.sync(t)
	}
	if got := f.limitArgs(applies); got != limits {
		t.Fatalf("limits %q, want %q", got, limits)
	}
	applies, mutations := f.applies(), f.mutations()
	for range 4 {
		f.sync(t)
		f.statusOf(t, applied, QuotaStatusApplied, "")
		f.statusOf(t, refused, QuotaStatusFailed, "UnsafeShrinkRejected")
	}
	err := f.a.ensureQuota(context.Background(), f.pv(t, refused), 0)
	if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), fmt.Sprintf(refusal, applied)) {
		t.Fatalf("err = %v", err)
	}
	if f.applies() != applies || f.mutations() != mutations {
		t.Fatalf("limits %q", f.limitArgs(applies))
	}
}

func TestSharedProjectKeepsTheLargerLimit(t *testing.T) {
	for _, smallFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("smaller first=%v", smallFirst), func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				big, small := "pv-0", "pv-new"
				first, second := larger, lesser
				if smallFirst {
					big, small, first, second = small, big, second, first
				}
				id := sharing(t, f, "team", first, second)
				want := id + "=3000"
				if smallFirst {
					want = id + "=1001 " + want
				}
				converged(t, f, want, big, small)
				if got := f.events.Count(small, events.QuotaShrinkRejected); got != 1 {
					t.Errorf("events = %d", got)
				}
				if got := strings.Count(f.logs.String(), setAsideLog); got != 1 {
					t.Errorf("warned %d times", got)
				}

				f.restart(t, 0)
				converged(t, f, id+"=3000", big, small)

				setCapacity(t, f.a, small, 2_048_000)
				converged(t, f, "", big, small)

				// The smaller one asks for more: now it is the other.
				setCapacity(t, f.a, small, 4_096_000)
				converged(t, f, id+"=4000", small, big)
			})
		})
	}
}

// Under two names the second is refused over the mapping, and the first can
// still be lowered.
func TestDifferentNamesStillLowerTheFirst(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		sharing(t, f, "", larger, lesser)
		f.sync(t)
		applies := f.applies()
		setCapacity(t, f.a, "pv-0", 2_048_000)
		for range 4 {
			f.sync(t)
		}
		f.statusOf(t, "pv-0", QuotaStatusApplied, "")
		if got := f.limitArgs(applies); got != f.own+"=2000" {
			t.Fatalf("limits %q", got)
		}
	})
}

// The hand-over: the old PV is Released and stops counting.
func TestSharedProjectWithAReleasedPV(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		id := sharing(t, f, "team", larger, larger)
		f.sync(t)
		f.change(t, "pv-0", func(pv *v1.PersistentVolume) { pv.Status.Phase = v1.VolumeReleased })
		setCapacity(t, f.a, "pv-new", lesser)
		applies := f.applies()
		f.sync(t)
		f.statusOf(t, "pv-new", QuotaStatusApplied, "")
		if got := f.limitArgs(applies); got != id+"=1001" {
			t.Fatalf("limits %q", got)
		}
	})
}

// A policy changing in between: the limit follows what the two ask for.
func TestSharedProjectUnderAChangingPolicy(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(2*oneGi))
	h.updatePV(t, func(pv *v1.PersistentVolume) { pv.Annotations = map[string]string{AnnotationProjectName: "team"} })
	second := h.pv(t, "pv1").DeepCopy()
	second.Name, second.UID, second.ResourceVersion = "pv2", "second", ""
	second.Spec.Capacity[v1.ResourceStorage] = *resource.NewQuantity(oneGi, resource.BinarySI)
	h.create(t, second)

	maxQuota := func(value string) {
		t.Helper()
		policies := h.dyn.Resource(quotapolicy.GroupVersionResource).Namespace("default")
		p, err := policies.Get(context.Background(), "cap", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		p.Object["spec"].(map[string]any)["maxQuota"] = value
		if _, err := policies.Update(context.Background(), p, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		max, second string
		limit       int64
	}{
		{max: "2Gi", second: QuotaStatusFailed, limit: 2 * oneGi},
		{max: "1536Mi", second: QuotaStatusFailed, limit: 3 * oneGi / 2},
		// Both clamped to one size: both applied.
		{max: "512Mi", second: QuotaStatusApplied, limit: oneGi / 2},
		{max: "2Gi", second: QuotaStatusFailed, limit: 2 * oneGi},
	} {
		maxQuota(step.max)
		for range 4 {
			h.sync(t)
			if got := h.limit(t); got != step.limit {
				t.Fatalf("max %s: limit = %d, want %d", step.max, got, step.limit)
			}
		}
		if got := h.pv(t, "pv2").Annotations[AnnotationQuotaStatus]; got != step.second {
			t.Errorf("max %s: pv2 = %s", step.max, got)
		}
		h.wantStatus(t, QuotaStatusApplied, "")
		h.restart(t)
	}
}

// Without a row a smaller size of a shared pair is refused as before (D4), not
// with the reason of D31.
func TestSharedProjectWithoutARow(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		id := sharing(t, f, "team", larger, larger)
		f.sync(t)
		f.removeLimit(t, id)
		f.dropRow(id)
		setCapacity(t, f.a, "pv-0", lesser)
		applies := f.applies()
		_, err := f.try(t, "pv-0", false)
		if !errors.Is(err, errUnsafeShrink) || strings.Contains(err.Error(), "same project name") || f.applies() != applies {
			t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
		}
	})
}

// A shared pair suspected brownfield holds no limit to lower: D31 is for a
// shrink only.
func TestSharedProjectWithoutALimitInForce(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		id := sharing(t, f, "team", larger, larger)
		f.sync(t)
		delete(f.a.appliedQuotas, f.paths[0])
		f.a.priorUsageFromDisk[f.paths[0]] = uint64(2 * larger)
		applies := f.applies()
		if limits, err := f.try(t, "pv-0", false); err != nil || limits != id+"=3000" {
			t.Fatalf("limits %q, err %v", f.limitArgs(applies), err)
		}
	})
}

// With no limit in force on the directory, the refusal is the row's, not D31's.
func TestSharedProjectWithNoneInForce(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		sharing(t, f, "team", larger, lesser)
		f.sync(t)
		f.a.appliedQuotas[f.paths[0]] = appliedQuota{enforcedBytes: larger, pvName: "pv-0", project: "team"}
		f.restoreOlder(t, 0)
		f.used[f.stale] = 2000
		delete(f.tags, f.paths[0])
		applies := f.applies()
		_, err := f.try(t, "pv-new", true)
		if !errors.Is(err, errUnsafeShrink) || strings.Contains(err.Error(), "same project name") || f.applies() != applies {
			t.Fatalf("err = %v, limits %q", err, f.limitArgs(applies))
		}
	})
}

// btrfs has no project to share: two PVs on a subvolume are as before.
func TestBtrfsSharedNameIsNotRefused(t *testing.T) {
	base := t.TempDir()
	limit := "8000000"
	withFakeRunner(t, &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
		if name == "btrfs" && len(args) > 2 && args[1] == "limit" {
			limit = args[2]
		}
		if name == "btrfs" && len(args) > 1 && args[0] == "qgroup" && args[1] == "show" {
			return []byte(fmt.Sprintf("0/257 16384 16384 %s none pv-0\n", limit)), nil
		}
		return nil, nil
	}})
	pv, path := brownfieldPV(t, base, "pv-0", 500_000, 0)
	pv.Annotations = map[string]string{AnnotationProjectName: "team"}
	other := pv.DeepCopy()
	other.Name, other.UID = "pv-other", "other"
	a := newTestAgentWithDirs(fake.NewSimpleClientset(pv, other), base, t.TempDir())
	a.fsType, a.quotaPath = quota.FSTypeBtrfs, base
	a.SetProcessAllNFS(true)
	a.appliedQuotas[path] = appliedQuota{enforcedBytes: 1_000_000, pvName: "pv-0"}
	if err := a.ensureQuota(context.Background(), pv, 0); err != nil || limit != "500000" {
		t.Fatalf("limit %s, err %v", limit, err)
	}
}

// syncLog runs five syncs and tells each one's limits, "L S" being the two
// statuses at its end.
func syncLog(t *testing.T, f *ownerFixture, id, big, small string) string {
	t.Helper()
	short := map[string]string{QuotaStatusApplied: "a", QuotaStatusFailed: "f"}
	var log []string
	for range 5 {
		from := f.applies()
		f.sync(t)
		limits := strings.ReplaceAll(f.limitArgs(from), id+"=", "")
		log = append(log, strings.TrimSpace(limits)+"/"+
			short[f.pv(t, big).Annotations[AnnotationQuotaStatus]]+short[f.pv(t, small).Annotations[AnnotationQuotaStatus]])
	}
	return strings.Join(log, ", ")
}

// kib is the limit the command for size carries; XFS rounds it to blocks.
func kib(t *testing.T, f *ownerFixture, size int64) string {
	t.Helper()
	return fmt.Sprint(size / 1024)
}

// failLimitOnce fails the first limit command for size.
func failLimitOnce(t *testing.T, f *ownerFixture, size int64) {
	t.Helper()
	want := kib(t, f, size)
	kernel, failed := f.runner.fn, false
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		sets := name == "setquota" && args[3] == want ||
			name == "xfs_quota" && len(args) > 2 && strings.HasPrefix(args[2], "limit -p bhard="+want+"k ")
		if sets && !failed {
			failed = true
			return nil, errors.New("boom")
		}
		return kernel(name, args...)
	}
}

// Every change to a settled pair, L larger than S, either order, with and
// without a restart before the next sync. Each sequence ends and stays; the
// two that dip below their end for one sync are D31's cost.
func TestSharedProjectSequences(t *testing.T) {
	const bigger = int64(4_096_000)
	for _, smallFirst := range []bool{false, true} {
		for _, restarted := range []bool{false, true} {
			t.Run(fmt.Sprintf("smaller first=%v/restart=%v", smallFirst, restarted), func(t *testing.T) {
				for _, change := range []string{"none", "L larger still", "L below S", "both", "L fails to grow"} {
					t.Run(change, func(t *testing.T) {
						forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
							big, small := "pv-0", "pv-new"
							first, second := larger, lesser
							if smallFirst {
								big, small, first, second = small, big, second, first
							}
							id := sharing(t, f, "team", first, second)
							syncLog(t, f, id, big, small)
							l, s := kib(t, f, larger), kib(t, f, lesser)
							half, mid, top := kib(t, f, 512_000), kib(t, f, 2_048_000), kib(t, f, bigger)
							quiet := func(status string, n int) string { return strings.Repeat(", /"+status, n) }
							var want string
							switch change {
							case "none":
								want = "/af" + quiet("af", 4)
								if restarted {
									want = l + "/af" + quiet("af", 4)
								}
							case "L larger still":
								setCapacity(t, f.a, big, 2_048_000)
								want = mid + "/af" + quiet("af", 4)
							case "L below S":
								setCapacity(t, f.a, big, 512_000)
								// S is judged again after L got its size.
								want = half + " " + s + "/aa" + quiet("fa", 4)
								if smallFirst {
									want = half + "/af, " + s + "/fa" + quiet("fa", 3)
								}
							case "both":
								setCapacity(t, f.a, big, 512_000)
								setCapacity(t, f.a, small, 512_000)
								want = half + " " + half + "/aa" + quiet("aa", 4)
								if smallFirst {
									want = half + "/af, " + half + "/aa" + quiet("aa", 3)
								}
							default:
								setCapacity(t, f.a, big, bigger)
								failLimitOnce(t, f, bigger)
								want = top + "/ff, " + top + "/af" + quiet("af", 3)
								// Without a record a failed PV claims nothing.
								if restarted && smallFirst {
									want = top + "/ff, " + s + " " + top + "/aa" + quiet("af", 3)
								}
							}
							if restarted {
								f.restart(t, 0)
							}
							if got := syncLog(t, f, id, big, small); got != want {
								t.Fatalf("got  %s\nwant %s", got, want)
							}
						})
					})
				}
			})
		}
	}
}

// pvThird adds a third Bound PV like pv-new.
func pvThird(t *testing.T, f *ownerFixture) {
	t.Helper()
	third := f.pv(t, "pv-new").DeepCopy()
	third.Name, third.UID, third.ResourceVersion = "pv-third", "third", ""
	delete(third.Annotations, AnnotationQuotaStatus)
	if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), third, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// The larger PV gone, its two successors of one size do not defend its limit
// against each other.
func TestSharedProjectSuccessors(t *testing.T) {
	for _, way := range []string{"deleted", "deleted unseen", "released", "restart"} {
		for _, seen := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/seen before=%v", way, seen), func(t *testing.T) {
				forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
					id := sharing(t, f, "team", larger, lesser)
					pvThird(t, f)
					if !seen {
						later := []*v1.PersistentVolume{f.pv(t, "pv-new"), f.pv(t, "pv-third")}
						for _, pv := range later {
							f.change(t, pv.Name, func(pv *v1.PersistentVolume) { pv.Status.Phase = v1.VolumePending })
						}
						f.sync(t)
						for _, pv := range later {
							f.change(t, pv.Name, func(pv *v1.PersistentVolume) { pv.Status.Phase = v1.VolumeBound })
						}
					} else {
						f.syncs(t, 2)
					}
					old := f.pv(t, "pv-0")
					switch way {
					case "released":
						f.change(t, "pv-0", func(pv *v1.PersistentVolume) { pv.Status.Phase = v1.VolumeReleased })
					default:
						if err := f.client.CoreV1().PersistentVolumes().Delete(context.Background(), "pv-0", metav1.DeleteOptions{}); err != nil {
							t.Fatal(err)
						}
						if way != "deleted unseen" {
							f.a.forgetAppliedQuotaForPV(old)
						}
					}
					if way == "restart" {
						f.restart(t, 0)
					}
					applies := f.applies()
					f.syncs(t, 2)
					limits := f.limitArgs(applies)
					applies = f.applies()
					for range 5 {
						f.sync(t)
						f.statusOf(t, "pv-new", QuotaStatusApplied, "")
						f.statusOf(t, "pv-third", QuotaStatusApplied, "")
					}
					if !strings.Contains(limits, id+"="+kib(t, f, lesser)) || strings.Contains(limits, id+"="+kib(t, f, larger)) || f.applies() != applies {
						t.Fatalf("limits %q, then %q", limits, f.limitArgs(applies))
					}
				})
			})
		}
	}
}

// A PV raised back to the limit in force claims it again, without a new apply.
func TestSharedProjectClaimReturns(t *testing.T) {
	for _, back := range []string{"pv-0", "pv-new"} {
		t.Run(back, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				sharing(t, f, "team", larger, larger)
				f.syncs(t, 2)
				sibling := other(back)
				setCapacity(t, f.a, back, 512_000)
				f.syncs(t, 2)
				f.statusOf(t, back, QuotaStatusFailed, "UnsafeShrinkRejected")
				setCapacity(t, f.a, back, larger)
				f.syncs(t, 2)
				f.statusOf(t, back, QuotaStatusApplied, "")
				applies := f.applies()
				setCapacity(t, f.a, sibling, lesser)
				for range 5 {
					f.sync(t)
					f.statusOf(t, sibling, QuotaStatusFailed, "UnsafeShrinkRejected")
				}
				if f.applies() != applies {
					t.Fatalf("limits %q", f.limitArgs(applies))
				}
			})
		})
	}
}

// Refused for its data, the larger PV keeps its limit; with data between the
// two sizes both stay refused until one of them is gone or renamed.
func TestSharedProjectRefusedForDataKeepsItsClaim(t *testing.T) {
	for _, way := range []string{"delete", "rename", "repoint"} {
		t.Run(way, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				id := sharing(t, f, "team", larger, larger)
				f.syncs(t, 2)
				f.used[id] = 1500
				setCapacity(t, f.a, "pv-0", 2_048_000)
				setCapacity(t, f.a, "pv-new", lesser)
				applies := f.applies()
				for range 5 {
					f.sync(t)
					f.statusOf(t, "pv-0", QuotaStatusFailed, "UnsafeShrinkRejected")
					f.statusOf(t, "pv-new", QuotaStatusFailed, "UnsafeShrinkRejected")
				}
				if f.applies() != applies {
					t.Fatalf("limits %q", f.limitArgs(applies))
				}
				switch way {
				case "delete":
					if err := f.client.CoreV1().PersistentVolumes().Delete(context.Background(), "pv-new", metav1.DeleteOptions{}); err != nil {
						t.Fatal(err)
					}
				case "rename":
					f.change(t, "pv-new", func(pv *v1.PersistentVolume) { pv.Annotations[AnnotationProjectName] = "other" })
				default:
					f.change(t, "pv-new", func(pv *v1.PersistentVolume) { pv.Spec.NFS.Path = "/exports/elsewhere" })
				}
				f.syncs(t, 5)
				f.statusOf(t, "pv-0", QuotaStatusApplied, "")
				if got := f.limitArgs(applies); got != id+"="+kib(t, f, 2_048_000) {
					t.Fatalf("limits %q", got)
				}
			})
		})
	}
}

// What makes a claim.
func TestClaimsLimit(t *testing.T) {
	f := newOwnerFixture(t, quota.FSTypeXFS)
	pv, path := f.pv(t, "pv-0"), f.paths[0]
	pv.Annotations = map[string]string{AnnotationProjectName: "team"}
	record := quotaOwner{uid: pv.UID, path: path, project: "team", enforcedBytes: larger}
	with := func(change func(o *quotaOwner)) *quotaOwner {
		o := record
		change(&o)
		return &o
	}
	for name, c := range map[string]struct {
		record        *quotaOwner
		status, limit string
		project       string
		want          bool
	}{
		"record":                  {record: &record, project: "team", want: true},
		"record, failed":          {record: &record, status: QuotaStatusFailed, project: "team", want: true},
		"given up":                {record: with(func(o *quotaOwner) { o.refused = true }), status: QuotaStatusApplied, limit: "3072000", project: "team"},
		"another path":            {record: with(func(o *quotaOwner) { o.path = "/elsewhere" }), project: "team"},
		"applied under a name":    {record: with(func(o *quotaOwner) { o.project = "old" }), project: "team"},
		"not above":               {record: with(func(o *quotaOwner) { o.enforcedBytes = lesser }), project: "team"},
		"another name now":        {record: &record, project: "else"},
		"annotations":             {status: QuotaStatusApplied, limit: "3072000", project: "team", want: true},
		"annotations, another ID": {record: with(func(o *quotaOwner) { o.uid, o.refused = "gone", true }), status: QuotaStatusApplied, limit: "3072000", project: "team", want: true},
		"annotations, failed":     {status: QuotaStatusFailed, limit: "3072000", project: "team"},
		"annotations, not above":  {status: QuotaStatusApplied, limit: "1025024", project: "team"},
		"annotations, no limit":   {status: QuotaStatusApplied, project: "team"},
	} {
		t.Run(name, func(t *testing.T) {
			f.a.quotaOwners = map[string]quotaOwner{}
			if c.record != nil {
				f.a.quotaOwners[pv.Name] = *c.record
			}
			asked := pv.DeepCopy()
			asked.Annotations[AnnotationQuotaStatus], asked.Annotations[AnnotationEnforcedLimitBytes] = c.status, c.limit
			if got := f.a.claimsLimit(asked, path, c.project, lesser); got != c.want {
				t.Fatalf("claims = %v", got)
			}
		})
	}
}

// Each refused PV of a path is warned about, and the refusal does not speak of
// usage.
func TestSharedProjectWarnsEachPV(t *testing.T) {
	forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
		sharing(t, f, "team", larger, lesser)
		f.syncs(t, 3)
		setCapacity(t, f.a, "pv-0", 512_000)
		setCapacity(t, f.a, "pv-new", larger)
		f.syncs(t, 3)
		for _, name := range []string{"pv-0", "pv-new"} {
			if got := f.events.Count(name, events.QuotaShrinkRejected); got != 1 {
				t.Errorf("%s: events = %d", name, got)
			}
		}
		if got := strings.Count(f.logs.String(), setAsideLog); got != 2 {
			t.Errorf("warned %d times", got)
		}
		err := f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0)
		if !errors.Is(err, errUnsafeShrink) || strings.Contains(err.Error(), "usage") {
			t.Fatalf("err = %v", err)
		}
	})
}

// The mark is set by D31 alone: not by a refusal for data, a missing row, a
// foreign directory or a walk not made yet. A successful apply ends it.
func TestOnlyASharerRefusalGivesUpTheClaim(t *testing.T) {
	for name, c := range map[string]struct {
		change func(t *testing.T, f *ownerFixture, id string)
		marked bool
	}{
		"sharer": {change: func(*testing.T, *ownerFixture, string) {}, marked: true},
		"data":   {change: func(_ *testing.T, f *ownerFixture, id string) { f.used[id] = 700 }},
		"no row": {change: func(t *testing.T, f *ownerFixture, id string) { f.removeLimit(t, id); f.dropRow(id) }},
		"foreign directory": {change: func(t *testing.T, f *ownerFixture, _ string) {
			f.tags[f.paths[0]] = foreignID
			f.a.usageWalk = func(context.Context, string) (uint64, error) { return 1 << 30, nil }
			setCapacity(t, f.a, "pv-0", 4_096_000)
		}},
		"not measured yet": {change: func(t *testing.T, f *ownerFixture, _ string) {
			f.tags[f.paths[0]] = foreignID
			f.a.usageDeferred = map[string]uint64{"/elsewhere": 0}
			setCapacity(t, f.a, "pv-0", 4_096_000)
		}},
	} {
		t.Run(name, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				id := sharing(t, f, "team", larger, larger)
				f.syncs(t, 2)
				setCapacity(t, f.a, "pv-0", 512_000)
				c.change(t, f, id)
				if _, err := f.try(t, "pv-0", false); !errors.Is(err, errUnsafeShrink) {
					t.Fatalf("err = %v", err)
				}
				if got := f.a.quotaOwners["pv-0"].refused; got != c.marked {
					t.Fatalf("refused = %v", got)
				}
				if c.marked {
					setCapacity(t, f.a, "pv-0", 4_096_000)
					if _, err := f.try(t, "pv-0", false); err != nil || f.a.quotaOwners["pv-0"].refused {
						t.Fatalf("err = %v, record %+v", err, f.a.quotaOwners["pv-0"])
					}
				}
			})
		})
	}
}

// The larger PV lowered below the data keeps the smaller one from lowering the
// limit, in either order.
func TestSharedProjectLoweredBelowItsData(t *testing.T) {
	for _, big := range []string{"pv-0", "pv-new"} {
		t.Run(big, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				id := sharing(t, f, "team", larger, larger)
				f.syncs(t, 2)
				f.used[id] = 700
				setCapacity(t, f.a, big, 512_000)
				applies := f.applies()
				f.syncs(t, 2)
				setCapacity(t, f.a, other(big), lesser)
				for range 5 {
					f.sync(t)
					f.statusOf(t, big, QuotaStatusFailed, "UnsafeShrinkRejected")
					f.statusOf(t, other(big), QuotaStatusFailed, "UnsafeShrinkRejected")
				}
				if f.applies() != applies {
					t.Fatalf("limits %q", f.limitArgs(applies))
				}
			})
		})
	}
}

// The warn-once entry of a PV goes with it, on the delete event and, where that
// is missed, at the next sync.
func TestRefusalWarningEntryIsDropped(t *testing.T) {
	for _, seen := range []bool{true, false} {
		t.Run(fmt.Sprintf("delete seen=%v", seen), func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				sharing(t, f, "team", larger, lesser)
				f.syncs(t, 2)
				key := rejection{"pv-new", f.paths[0]}
				if _, ok := f.a.shrinkGuardRejectWarned[key]; !ok {
					t.Fatalf("warned = %v", f.a.shrinkGuardRejectWarned)
				}
				pv := f.pv(t, "pv-new")
				if err := f.client.CoreV1().PersistentVolumes().Delete(context.Background(), "pv-new", metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
				if seen {
					f.a.forgetAppliedQuotaForPV(pv)
				} else {
					f.sync(t)
				}
				if _, ok := f.a.shrinkGuardRejectWarned[key]; ok {
					t.Fatal("entry kept")
				}
			})
		})
	}
}
