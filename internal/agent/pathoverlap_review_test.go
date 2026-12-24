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
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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

// Takeover: a volume reaching the path by basename alone yields to one that
// names it; every other pair keeps the refusal.
func TestTakeover_BasenameHolder(t *testing.T) {
	const direct, guess = "/data/pvc-fb", "/elsewhere/pvc-fb"
	for name, tc := range map[string]struct {
		holder, claimant string
		takesOver        bool
	}{
		"direct claimant, basename holder": {guess, direct, true},
		"basename claimant, direct holder": {direct, guess, false},
		"both direct":                      {direct, direct, false},
		"both basename":                    {guess, "/other/pvc-fb", false},
		"holder spelled with two slashes":  {"/" + direct, direct, false},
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
			err := f.a.retireStaleMapping(context.Background(), claimant, path, project, f.a.hashProjectName(project), oneGi, false)
			if tc.takesOver {
				if err != nil || strings.Contains(f.mappings(t), "holder") {
					t.Errorf("err = %v, mappings:\n%s", err, f.mappings(t))
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "still uses the mapping") || f.mappings(t) != before {
				t.Errorf("err = %v, mappings:\n%s", err, f.mappings(t))
			}
		})
	}
}

// The agent applies this holder to a directory its attributes, as the driver
// reads them, do not name. It reaches it directly, so it is still a user.
func TestTakeover_DirectHolderIsAUser(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.a.provisionerName = "nfs.csi.k8s.io" // the holder's driver
	path := filepath.Join(f.a.nfsBasePath, "pvc-holder")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	f.create(t, csiPV("pvc-holder", map[string]string{"share": "/data", "SubDir": "real"}))
	f.sync(t)
	claimant := f.create(t, newBoundPV("pvc-claimant", "/data/pvc-holder", 1))
	project, before := f.a.getProjectName(claimant), f.mappings(t)

	f.a.mu.Lock()
	defer f.a.mu.Unlock()
	err := f.a.retireStaleMapping(context.Background(), claimant, path, project, f.a.hashProjectName(project), oneGi, false)
	if err == nil || !strings.Contains(err.Error(), "still uses the mapping") || f.mappings(t) != before {
		t.Errorf("err = %v, mappings:\n%s", err, f.mappings(t))
	}
}

// The basename volume was applied first; the one naming the directory gets it.
func TestTakeover_DirectVolumeAfterBasenameVolume(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		t.Run(fsType, func(t *testing.T) {
			f, _ := newGuardFixture(t, fsType, "/data")
			f.create(t, newBoundPV("pvc-fb1", "/elsewhere/pvc-fb", 1))
			f.sync(t)
			f.statusOf(t, "pvc-fb1", QuotaStatusApplied, "")
			f.create(t, newBoundPV("pvc-real", "/data/pvc-fb", 1))
			f.sync(t)
			f.sync(t)
			f.sync(t)
			f.statusOf(t, "pvc-fb1", QuotaStatusFailed, v1alpha1.ReasonPathOverlap)
			f.statusOf(t, "pvc-real", QuotaStatusApplied, "")
		})
	}
}
