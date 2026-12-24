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

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

var overlapBackends = []string{quota.FSTypeXFS, quota.FSTypeBtrfs}

// A directory above another volume's gets nothing; the one below is applied.
func TestPathOverlap_Ancestor(t *testing.T) {
	for _, fsType := range overlapBackends {
		t.Run(fsType, func(t *testing.T) {
			f, commands := newGuardFixture(t, fsType, "/data")
			f.create(t, newBoundPV("child", "/data/ns/pvc", 1))
			parent := f.create(t, newBoundPV("parent", "/data/ns", 2))

			if err := f.a.ensureQuota(context.Background(), parent, 0); err == nil {
				t.Error("ensureQuota accepted a directory above another volume's")
			}
			assertUntouched(t, f)
			f.statusOf(t, "parent", QuotaStatusFailed, "PathOverlap")

			f.sync(t)
			if got := f.status(t, "child"); got != QuotaStatusApplied {
				t.Errorf("child status = %q, want applied", got)
			}
			if n := commands(); n != 1 && fsType == quota.FSTypeBtrfs {
				t.Errorf("limits set = %d, want the child's only", n)
			}
		})
	}
}

// The basename mapping must not reach a directory a direct mapping owns.
func TestPathOverlap_Fallback(t *testing.T) {
	for _, fsType := range overlapBackends {
		for name, tc := range map[string]struct{ direct, fallback string }{
			"equals":   {"/data/pvc-fb", "/elsewhere/pvc-fb"},
			"contains": {"/data/ns/pvc", "/elsewhere/ns"},
		} {
			t.Run(fsType+"/"+name, func(t *testing.T) {
				f, commands := newGuardFixture(t, fsType, "/data")
				f.create(t, newBoundPV("direct", tc.direct, 1))
				f.sync(t)
				applied, mappings := commands(), f.mappings(t)
				other := f.create(t, newBoundPV("fb", tc.fallback, 2))

				if err := f.a.ensureQuota(context.Background(), other, 0); err == nil {
					t.Error("ensureQuota accepted the basename mapping")
				}
				if n := commands(); n != applied {
					t.Errorf("apply commands ran: %d -> %d", applied, n)
				}
				if got := f.mappings(t); got != mappings {
					t.Errorf("mappings changed:\n%s", got)
				}
				f.statusOf(t, "fb", QuotaStatusFailed, "PathOverlap")
			})
		}
	}
}

// Every clause of the rule, including the one no PV can reach: a basename
// mapping is one level below the base path, so nothing direct lies above it.
func TestPathOverlap_Rule(t *testing.T) {
	direct := func(path string) pvpath.LocalPath { return pvpath.LocalPath{Path: path} }
	guess := func(path string) pvpath.LocalPath { return pvpath.LocalPath{Path: path, Fallback: true} }
	for name, tc := range map[string]struct {
		mine, other pvpath.LocalPath
		want        bool
	}{
		"holds a direct one":         {direct("/e/a"), direct("/e/a/b"), true},
		"holds a guess":              {direct("/e/a"), guess("/e/a/b"), true},
		"inside another":             {direct("/e/a/b"), direct("/e/a"), false},
		"same, both direct":          {direct("/e/a"), direct("/e/a"), false},
		"same, both guesses":         {guess("/e/a"), guess("/e/a"), false},
		"guess equals direct":        {guess("/e/a"), direct("/e/a"), true},
		"guess holds direct":         {guess("/e/a"), direct("/e/a/b"), true},
		"guess inside direct":        {guess("/e/a/b"), direct("/e/a"), true},
		"guess inside a guess":       {guess("/e/a/b"), guess("/e/a"), false},
		"direct equals a guess":      {direct("/e/a"), guess("/e/a"), false},
		"sibling with shared prefix": {direct("/e/a"), direct("/e/ab"), false},
		"guess beside a direct one":  {guess("/e/a"), direct("/e/ab"), false},
	} {
		if got := overlaps(tc.mine, tc.other); got != tc.want {
			t.Errorf("%s: overlaps = %v, want %v", name, got, tc.want)
		}
	}
}

// The message has to say which volume and where.
func TestPathOverlap_Message(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("child", "/data/ns/pvc", 1))
	parent := f.create(t, newBoundPV("parent", "/data/ns", 1))
	err := f.a.ensureQuota(context.Background(), parent, 0)
	if !errors.Is(err, errPathOverlap) {
		t.Fatalf("ensureQuota = %v, want errPathOverlap", err)
	}
	dir := filepath.Join(f.a.nfsBasePath, "ns")
	for _, want := range []string{"parent", "child", dir + " ", filepath.Join(dir, "pvc")} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not name %q", err, want)
		}
	}
}

// Volumes the rule allows.
func TestPathOverlap_Allowed(t *testing.T) {
	with := func(pv *v1.PersistentVolume, change func(*v1.PersistentVolume)) *v1.PersistentVolume {
		change(pv)
		return pv
	}
	child := func(change func(*v1.PersistentVolume)) *v1.PersistentVolume {
		return with(newBoundPV("other", "/data/ns/pvc", 1), change)
	}
	for name, tc := range map[string]struct{ mine, other *v1.PersistentVolume }{
		"inside another":        {newBoundPV("mine", "/data/ns/pvc", 1), newBoundPV("other", "/data/ns", 1)},
		"same directory":        {newBoundPV("mine", "/data/ns/pvc", 1), newBoundPV("other", "/data/ns/pvc", 1)},
		"same guess":            {newBoundPV("mine", "/x/pvc-fb", 1), newBoundPV("other", "/y/pvc-fb", 1)},
		"guess alone":           {newBoundPV("mine", "/elsewhere/pvc-fb", 1), nil},
		"other released":        {newBoundPV("mine", "/data/ns", 1), child(func(pv *v1.PersistentVolume) { pv.Status.Phase = v1.VolumeReleased })},
		"other not on the node": {newBoundPV("mine", "/data/ns", 1), newBoundPV("other", "/data/ns/elsewhere", 1)},
		"other is a file":       {newBoundPV("mine", "/data/ns", 1), newBoundPV("other", "/data/ns/afile", 1)},
		"other below a file":    {newBoundPV("mine", "/data/ns", 1), newBoundPV("other", "/data/ns/afile/x", 1)},
		"other climbs":          {newBoundPV("mine", "/data/ns", 1), newBoundPV("other", "/data/ns/x/../pvc", 1)},
		"other is the export":   {newBoundPV("mine", "/elsewhere/pvc-fb", 1), newBoundPV("other", "/data", 1)},
		"other has no path":     {newBoundPV("mine", "/data/ns", 1), child(func(pv *v1.PersistentVolume) { pv.Spec.NFS = nil })},
	} {
		for _, fsType := range overlapBackends {
			t.Run(fsType+"/"+name, func(t *testing.T) {
				f, commands := newGuardFixture(t, fsType, "/data")
				if tc.other != nil {
					f.create(t, tc.other.DeepCopy())
				}
				mine := f.create(t, tc.mine.DeepCopy())
				if err := f.a.ensureQuota(context.Background(), mine, 0); err != nil {
					t.Fatalf("ensureQuota: %v", err)
				}
				if got := f.status(t, "mine"); got != QuotaStatusApplied || commands() == 0 {
					t.Errorf("status = %q, commands = %d, want applied", got, commands())
				}
			})
		}
	}
}

// Volumes of other drivers and sources, and ones this agent does not manage,
// count.
func TestPathOverlap_UnmanagedAndCSIVolumesCount(t *testing.T) {
	for name, other := range map[string]*v1.PersistentVolume{
		"csi share and subDir": csiPV("other", map[string]string{"share": "/data", "subDir": "ns/pvc"}),
		"unannotated native":   newBoundPV("other", "/data/ns/pvc", 1),
		"hostPath": func() *v1.PersistentVolume {
			pv := newBoundPV("other", "", 1)
			pv.Spec.NFS, pv.Spec.HostPath = nil, &v1.HostPathVolumeSource{Path: "/data/ns/pvc"}
			return pv
		}(),
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
			f.a.SetProcessAllNFS(false)
			f.create(t, other)
			mine := f.create(t, newBoundPV("mine", "/data/ns", 1))
			if err := f.a.ensureQuota(context.Background(), mine, 0); !errors.Is(err, errPathOverlap) {
				t.Errorf("ensureQuota = %v, want errPathOverlap", err)
			}
			assertUntouched(t, f)
		})
	}
}

// An applied volume is judged again each sync, and recovers by itself.
func TestPathOverlap_ChildAppearsAndGoes(t *testing.T) {
	for _, fsType := range overlapBackends {
		t.Run(fsType, func(t *testing.T) {
			f, commands := newGuardFixture(t, fsType, "/data")
			f.create(t, newBoundPV("parent", "/data/ns", 2))
			f.sync(t)
			f.statusOf(t, "parent", QuotaStatusApplied, "")

			f.create(t, newBoundPV("child", "/data/ns/pvc", 1))
			f.sync(t)
			f.statusOf(t, "parent", QuotaStatusFailed, v1alpha1.ReasonPathOverlap)
			f.statusOf(t, "child", QuotaStatusApplied, "")
			// The child is applied once more, in case the parent had been
			// applied over it; after that nothing runs.
			f.sync(t)
			applied, updates := commands(), f.pvUpdates()
			f.sync(t)
			if commands() != applied || f.pvUpdates() != updates {
				t.Errorf("repeat pass: commands %d->%d, updates %d->%d", applied, commands(), updates, f.pvUpdates())
			}

			f.deletePV(t, "child")
			f.sync(t)
			f.statusOf(t, "parent", QuotaStatusApplied, "")
			if commands() <= applied {
				t.Error("the parent's limit was not applied again")
			}
		})
	}
}

// A full sync checks with the list it already has.
func TestPathOverlap_SyncListsOnce(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("a", "/data/ns/pvc", 1))
	f.create(t, newBoundPV("b", "/data/real/pvc", 1))
	f.client.ClearActions()
	f.sync(t)
	lists := 0
	for _, action := range f.client.Actions() {
		if action.Matches("list", "persistentvolumes") {
			lists++
		}
	}
	if lists != 1 {
		t.Errorf("PV lists in one sync = %d, want 1", lists)
	}
}
