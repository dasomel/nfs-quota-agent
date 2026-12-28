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

// The cost: both lowered to one smaller size are refused. Deleting or
// re-pointing one of them, or giving either another name, gets the other its
// size.
func TestSharedProjectLoweredTogether(t *testing.T) {
	for _, way := range []string{"delete pv-new", "delete pv-0", "rename pv-new", "rename pv-0", "repoint pv-new"} {
		t.Run(way, func(t *testing.T) {
			forXFSAndExt4(t, func(t *testing.T, f *ownerFixture) {
				id := sharing(t, f, "team", larger, larger)
				f.sync(t)
				setCapacity(t, f.a, "pv-0", lesser)
				setCapacity(t, f.a, "pv-new", lesser)
				applies := f.applies()
				for range 4 {
					f.sync(t)
					f.statusOf(t, "pv-0", QuotaStatusFailed, "UnsafeShrinkRejected")
					f.statusOf(t, "pv-new", QuotaStatusFailed, "UnsafeShrinkRejected")
				}
				if f.applies() != applies {
					t.Fatalf("limits %q", f.limitArgs(applies))
				}
				verb, name, _ := strings.Cut(way, " ")
				left := map[string]string{"pv-0": "pv-new", "pv-new": "pv-0"}[name]
				switch verb {
				case "repoint":
					f.change(t, name, func(pv *v1.PersistentVolume) { pv.Spec.NFS.Path = "/exports/elsewhere" })
				case "delete":
					if err := f.client.CoreV1().PersistentVolumes().Delete(context.Background(), name, metav1.DeleteOptions{}); err != nil {
						t.Fatal(err)
					}
				default:
					f.change(t, name, func(pv *v1.PersistentVolume) { pv.Annotations[AnnotationProjectName] = "other" })
				}
				for range 4 {
					f.sync(t)
				}
				f.statusOf(t, left, QuotaStatusApplied, "")
				if got := f.limitArgs(applies); got != id+"=1001" {
					t.Fatalf("limits %q", got)
				}
				if verb == "rename" {
					f.statusOf(t, name, QuotaStatusFailed, f.pv(t, name).Annotations[AnnotationQuotaStatusReason])
				}
			})
		})
	}
}

// A policy changing in between: the limit never goes down.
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
		// Lowering is refused, the larger one's too: the limit stays.
		{max: "1536Mi", second: QuotaStatusFailed, limit: 2 * oneGi},
		{max: "512Mi", second: QuotaStatusFailed, limit: 2 * oneGi},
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
		want := QuotaStatusApplied
		if step.max != "2Gi" {
			want = QuotaStatusFailed
		}
		h.wantStatus(t, want, map[string]string{QuotaStatusFailed: "UnsafeShrinkRejected"}[want])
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
