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
	"os"
	"path/filepath"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// share creates pv-b on pv-a's path and project asking for 4 MiB, in the
// given phase.
func (f *restarted) share(t *testing.T, phase v1.PersistentVolumePhase) {
	t.Helper()
	pv := withCapacity(f.pv, "uid-b", 4*mib)
	pv.Name, pv.ResourceVersion, pv.Status.Phase = "pv-b", "", phase
	pv.Annotations = map[string]string{AnnotationProjectName: f.a.getProjectName(f.pv)}
	if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), pv, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create pv-b: %v", err)
	}
}

// deleted is a deletion the watch delivered.
func (f *restarted) deleted(t *testing.T, name string) {
	t.Helper()
	pv := f.get(t, name)
	f.remove(t, name)
	f.a.forgetAppliedQuotaForPV(pv)
}

// shareListed is share followed by a sync that lists pv-b and leaves no
// trace of an apply for it.
func (f *restarted) shareListed(t *testing.T) {
	t.Helper()
	entry := f.a.appliedQuotas[f.path]
	f.share(t, v1.VolumeBound)
	f.sync(t)
	f.a.appliedQuotas[f.path] = entry
	delete(f.a.quotaOwners, "pv-b")
}

// shrink writes 2 MiB into the directory and asks name for 1 MiB.
func (f *restarted) shrink(t *testing.T, name string) {
	t.Helper()
	f.state.setUsedBytes(2 * mib)
	setCapacity(t, f.a, name, mib)
	f.sync(t)
}

// Deleting one of two Bound PVs on a path keeps what guards the other one.
func TestStaleStartupSharedPathDeletedEvent(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *restarted){
		// Only the start-up limit knows the limit in force.
		"start-up limit": func(t *testing.T, f *restarted) {
			f.shareListed(t)
			delete(f.a.appliedQuotas, f.path)
		},
		// Only the deleted PV's cache entry does.
		"the deleted volume's cache entry": func(t *testing.T, f *restarted) {
			f.shareListed(t)
			delete(f.a.priorEnforcedFromDisk, f.path)
		},
		// pv-b was applied after the last list, from a watch event.
		"known by its apply only": func(t *testing.T, f *restarted) {
			f.share(t, v1.VolumeBound)
			if err := f.a.ensureQuota(context.Background(), f.get(t, "pv-b"), 0); err != nil {
				t.Fatalf("apply pv-b: %v", err)
			}
			delete(f.a.appliedQuotas, f.path)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRestarted(t, 0)
			prepare(t, f)
			f.deleted(t, "pv-a")
			f.shrink(t, "pv-b")
			f.wantShrinkRefused(t, "pv-b")
		})
	}
}

// The deleted PV's cache entry stays as evidence only: a new PV of its name is
// not served by it.
func TestStaleStartupSharedPathSameNameAgain(t *testing.T) {
	f := newRestarted(t, 0)
	f.shareListed(t)
	f.deleted(t, "pv-a")
	if got := f.a.appliedQuotas[f.path]; !got.reapply || got.pvName != "" || got.enforcedBytes != 4*mib {
		t.Fatalf("applied = %+v, want 4 MiB to apply again, owned by nobody", got)
	}
}

// pv-b's own cache entry is left alone.
func TestStaleStartupSharedPathKeepsTheOthersEntry(t *testing.T) {
	f := newRestarted(t, 0)
	f.share(t, v1.VolumeBound)
	f.sync(t)
	want := appliedQuota{enforcedBytes: 4 * mib, pvName: "pv-b"}
	f.a.appliedQuotas[f.path] = want
	f.deleted(t, "pv-a")
	if got := f.a.appliedQuotas[f.path]; got != want {
		t.Fatalf("applied = %+v, want %+v", got, want)
	}
}

// Nothing is kept for a PV that is gone too, or that is not Bound.
func TestStaleStartupSharedPathFreed(t *testing.T) {
	for name, free := range map[string]func(*testing.T, *restarted){
		"both deleted": func(t *testing.T, f *restarted) {
			f.share(t, v1.VolumeBound)
			f.sync(t)
			f.deleted(t, "pv-a")
			f.deleted(t, "pv-b")
		},
		"the other is Released": func(t *testing.T, f *restarted) {
			f.share(t, v1.VolumeReleased)
			f.sync(t)
			f.deleted(t, "pv-a")
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRestarted(t, 0)
			free(t, f)
			if _, ok := f.a.priorEnforcedFromDisk[f.path]; ok {
				t.Fatal("start-up limit kept")
			}
			if _, ok := f.a.appliedQuotas[f.path]; ok {
				t.Fatal("applied entry kept")
			}
		})
	}
}

// The directory is replaced between the report read and the look at it: the
// limit read belongs to the old one.
func TestStaleStartupLimitReplacedDuringPrime(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeBtrfs} {
		t.Run(fsType, func(t *testing.T) {
			f := newAboveLimit(t, fsType)
			if err := os.MkdirAll(f.path, 0o755); err != nil {
				t.Fatalf("mkdir: %v", err)
			}
			f.apply(t, 4*mib)
			inner, replaced := f.runner.fn, false
			f.runner.fn = func(name string, args ...string) ([]byte, error) {
				out, err := inner(name, args...)
				report := name == "xfs_quota" && len(args) > 2 && args[2] != "" && args[2][0] == 'r' ||
					name == "btrfs" && len(args) > 1 && args[1] == "show"
				if report && !replaced {
					replaced = true
					recreate(t, f.path, 0)
				}
				return out, err
			}

			f.a.primeAppliedQuotasFromDiskOnce()

			if !replaced || !f.a.primed {
				t.Fatalf("replaced = %v, primed = %v", replaced, f.a.primed)
			}
			if limit, ok := f.a.priorEnforcedFromDisk[f.path]; ok {
				t.Fatalf("stored the limit of the replaced directory: %d", limit.bytes)
			}
		})
	}
}

// A directory that cannot be read keeps its limit.
func TestStaleStartupLimitKeptWhenUnreadable(t *testing.T) {
	f := newRestarted(t, 0)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatalf("write: %v", err)
	}
	path := filepath.Join(file, "volume") // Lstat: not a directory
	f.a.priorEnforcedFromDisk[path] = f.a.priorEnforcedFromDisk[f.path]
	if got := f.a.startupLimitLocked(path); got != 4*mib {
		t.Fatalf("limit = %d, want %d", got, 4*mib)
	}
}

// D1: a path no PV names loses its limit, not the recorded usage.
func TestStaleStartupPruneKeepsUsage(t *testing.T) {
	f := newRestarted(t, mib/2)
	delete(f.a.quotaOwners, "pv-a")
	f.remove(t, "pv-a")
	f.sync(t)
	if _, ok := f.a.priorEnforcedFromDisk[f.path]; ok {
		t.Fatal("limit kept")
	}
	if got := f.a.priorUsageFromDisk[f.path]; got != mib/2 {
		t.Fatalf("usage = %d, want %d", got, mib/2)
	}
}

// Identities are taken for both levels the report walks, and for a mapped
// directory below them.
func TestStaleStartupDirIdentities(t *testing.T) {
	a, _, _ := ensureQuotaFixture(t, 1)
	paths := []string{
		filepath.Join(a.nfsBasePath, "flat"),
		filepath.Join(a.nfsBasePath, "ns", "claim"),
		filepath.Join(a.nfsBasePath, "a", "b", "c"),
	}
	for _, path := range paths {
		if err := os.MkdirAll(path, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
	}
	if err := os.WriteFile(a.projectsFile, []byte("1:"+paths[2]+"\n"), 0o644); err != nil {
		t.Fatalf("write projects: %v", err)
	}
	got := a.dirIdentities()
	for _, path := range paths {
		if got[path] == nil {
			t.Errorf("no identity for %s", path)
		}
	}
}
