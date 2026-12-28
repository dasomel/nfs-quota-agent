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
	"path/filepath"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// A terminating PV may still be mounted by pods: it counts while it is Bound.
func TestPathOverlap_TerminatingVolumeCounts(t *testing.T) {
	for _, fsType := range overlapBackends {
		t.Run(fsType, func(t *testing.T) {
			f, commands := newGuardFixture(t, fsType, "/data")
			f.create(t, newBoundPV("child", "/data/ns/pvc", 1))
			f.create(t, newBoundPV("parent", "/data/ns", 2))
			f.sync(t)
			f.sync(t) // the child, applied again after the parent's refusal
			f.statusOf(t, "parent", QuotaStatusFailed, v1alpha1.ReasonPathOverlap)
			applied := commands()

			child := f.pv(t, "child")
			now := metav1.Now()
			child.DeletionTimestamp = &now
			if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), child, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			f.sync(t)
			f.statusOf(t, "parent", QuotaStatusFailed, v1alpha1.ReasonPathOverlap)
			if n := commands(); n != applied {
				t.Errorf("apply commands ran: %d -> %d", applied, n)
			}
		})
	}
}

// commandsFor counts the apply commands that name dir.
func (f *enforceFixture) commandsFor(dir string) int {
	n := 0
	for _, c := range f.runner.callsSnapshot() {
		joined := strings.Join(c.args, " ")
		if strings.Contains(joined, "project -s -p "+dir+" ") {
			n++
		}
	}
	return n
}

// A parent applied from a list older than the child has taken the child's
// files. Refusing it applies the child again, once.
func TestPathOverlap_StaleListChildIsReapplied(t *testing.T) {
	f, commands := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("child", "/data/ns/pvc", 1))
	f.sync(t)
	parent := f.create(t, newBoundPV("parent", "/data/ns", 2))
	stale := &passUsageSnapshot{volumes: f.a.volumeDirs(nil)}
	if _, err := f.a.ensureQuotaMutatedWith(context.Background(), parent, 0, stale, nil); err != nil {
		t.Fatalf("apply from the stale list: %v", err)
	}
	child := filepath.Join(f.a.nfsBasePath, "ns", "pvc")
	before := f.commandsFor(child)

	f.sync(t)
	f.sync(t)
	f.statusOf(t, "parent", QuotaStatusFailed, v1alpha1.ReasonPathOverlap)
	f.statusOf(t, "child", QuotaStatusApplied, "")
	if got := f.commandsFor(child) - before; got != 1 {
		t.Errorf("child assigned again %d times, want 1", got)
	}
	steady := commands()
	f.sync(t)
	f.sync(t)
	if n := commands(); n != steady {
		t.Errorf("steady refused parent: apply commands %d -> %d", steady, n)
	}
}

// Every spelling a CSI NFS volume can use for its directory counts.
func TestPathOverlap_CSIChildren(t *testing.T) {
	for name, attrs := range map[string]map[string]string{
		"share only":       {"share": "/data/ns/pvc"},
		"templated subDir": {"share": "/data/ns/pvc", "subDir": "${pvc.metadata.name}"},
		"SubDir spelling":  {"share": "/data", "SubDir": "ns/pvc"},
		"Share spelling":   {"Share": "/data/ns/pvc"},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
			f.create(t, csiPV("child", attrs))
			parent := f.create(t, newBoundPV("parent", "/data/ns", 1))
			if err := f.a.ensureQuota(context.Background(), parent, 0); !errors.Is(err, errPathOverlap) {
				t.Errorf("ensureQuota = %v, want errPathOverlap", err)
			}
			assertUntouched(t, f)
		})
	}
}

func TestPathOverlap_DoubleLeadingSlash(t *testing.T) {
	for name, tc := range map[string]struct{ mine, other string }{
		"on the other volume":  {"/data/ns", "//data/ns/pvc"},
		"on the judged volume": {"//data/ns", "/data/ns/pvc"},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
			f.create(t, newBoundPV("other", tc.other, 1))
			mine := f.create(t, newBoundPV("mine", tc.mine, 1))
			if err := f.a.ensureQuota(context.Background(), mine, 0); !errors.Is(err, errPathOverlap) {
				t.Errorf("ensureQuota = %v, want errPathOverlap", err)
			}
			assertUntouched(t, f)
		})
	}
}

// Takeover: every bound volume that reaches the path is a user of it, by
// basename too, so no claimant gets the mapping of a live one.
func TestTakeover_BasenameHolder(t *testing.T) {
	const direct, guess = "/data/pvc-fb", "/elsewhere/pvc-fb"
	for name, tc := range map[string]struct{ holder, claimant string }{
		"direct claimant, basename holder": {guess, direct},
		"basename claimant, direct holder": {direct, guess},
		"both direct":                      {direct, direct},
		"both basename":                    {guess, "/other/pvc-fb"},
		"holder spelled with two slashes":  {"/" + direct, direct},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
			f.create(t, newBoundPV("pvc-holder", tc.holder, 1))
			f.sync(t)
			claimant := f.create(t, newBoundPV("pvc-claimant", tc.claimant, 1))
			path := filepath.Join(f.a.nfsBasePath, "pvc-fb")
			project := f.a.getProjectName(claimant)
			before := f.mappings(t)

			f.a.mu.Lock()
			defer f.a.mu.Unlock()
			err := f.a.retireStaleMapping(context.Background(), claimant, path, project, f.a.hashProjectName(project), oneGi, false, nil)
			if err == nil || !strings.Contains(err.Error(), "still uses the mapping") || f.mappings(t) != before {
				t.Errorf("err = %v, mappings:\n%s", err, f.mappings(t))
			}
		})
	}
}

// A volume naming the directory another reaches by basename does not get it:
// the holder keeps its mapping and limit, and both stay failed until an
// administrator removes or re-points one (D18).
func TestTakeover_DirectVolumeAfterBasenameVolume(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		t.Run(fsType, func(t *testing.T) {
			f, commands := newGuardFixture(t, fsType, "/data")
			f.create(t, newBoundPV("pvc-fb1", "/srv/pvc-fb", 5))
			f.sync(t)
			f.statusOf(t, "pvc-fb1", QuotaStatusApplied, "")
			dir := filepath.Join(f.a.nfsBasePath, "pvc-fb")
			applied, assigned, mappings := commands(), f.commandsFor(dir), f.mappings(t)

			f.create(t, newBoundPV("pvc-real", "/data/pvc-fb", 1))
			round := func() {
				f.sync(t)
				processOne(t, f, f.pv(t, "pvc-real"))
				processOne(t, f, f.pv(t, "pvc-fb1"))
			}
			round()
			updates := f.pvUpdates()
			for range 3 {
				round()
				f.statusOf(t, "pvc-fb1", QuotaStatusFailed, v1alpha1.ReasonPathOverlap)
				f.statusOf(t, "pvc-real", QuotaStatusFailed, v1alpha1.ReasonEnforcementFailed)
			}
			if n := f.pvUpdates(); n != updates {
				t.Errorf("PV updates in the standoff: %d -> %d", updates, n)
			}
			if got := f.mappings(t); got != mappings {
				t.Errorf("mappings changed:\n%s", got)
			}
			if commands() != applied || f.commandsFor(dir) != assigned {
				t.Errorf("apply commands ran: %d -> %d", applied, commands())
			}

			// The way out: remove the basename volume.
			f.deletePV(t, "pvc-fb1")
			f.sync(t)
			f.statusOf(t, "pvc-real", QuotaStatusApplied, "")
		})
	}
}

// With limits not enforced, the full sync and the watch path give an
// overlapping volume the same reason, so its status is written once.
func TestPathOverlap_NotEnforcedStatusIsStable(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.set(enforceOff)
	f.create(t, newBoundPV("child", "/data/ns/pvc", 1))
	f.create(t, newBoundPV("parent", "/data/ns", 2))
	f.client.ClearActions()
	for range 3 {
		f.sync(t)
		processOne(t, f, f.pv(t, "parent"))
	}
	writes := 0
	for _, action := range f.client.Actions() {
		update, ok := action.(k8stesting.UpdateAction)
		if ok && update.GetObject().(*v1.PersistentVolume).Name == "parent" {
			writes++
		}
	}
	if writes != 1 {
		t.Errorf("status writes for the overlapping PV = %d, want 1", writes)
	}
	f.statusOf(t, "parent", QuotaStatusFailed, v1alpha1.ReasonLimitsNotEnforced)
}
