package agent

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/status"
)

func claimedPV(name, nfsPath, namespace, claim string) *v1.PersistentVolume {
	pv := newBoundPV(name, nfsPath, 2)
	pv.Spec.ClaimRef = &v1.ObjectReference{Namespace: namespace, Name: claim}
	return pv
}

func (f *enforceFixture) wantLabels(t *testing.T, want map[string]status.VolumeLabels) {
	t.Helper()
	got := map[string]status.VolumeLabels{}
	for path, labels := range f.a.VolumeLabels() {
		rel, err := filepath.Rel(f.a.nfsBasePath, path)
		if err != nil {
			t.Fatal(err)
		}
		got[rel] = labels
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("labels = %v, want %v", got, want)
	}
}

func TestVolumeLabels_SyncReplacesSnapshot(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.wantLabels(t, map[string]status.VolumeLabels{}) // nothing before the first sync

	f.createPV(t, claimedPV("pv-1", "/exports/ns1/data", "ns1", "data"))
	f.createPV(t, claimedPV("pv-2", "/exports/ns2/data", "ns2", "data"))
	// Labelled whether or not this agent limits it, as the dashboard does.
	released := claimedPV("pv-old", "/exports/old", "ns1", "old")
	released.Status.Phase = v1.VolumeReleased
	f.createPV(t, released)
	unclaimed := newBoundPV("pv-free", "/exports/free", 2)
	unclaimed.Spec.ClaimRef = nil
	f.createPV(t, unclaimed)
	// Neither a PV that is not NFS nor one outside the export names a directory.
	local := claimedPV("pv-local", "", "ns1", "local")
	local.Spec.NFS = nil
	f.createPV(t, local)
	f.createPV(t, claimedPV("pv-out", "/exports/../../out", "ns1", "out"))
	f.sync(t)
	f.wantLabels(t, map[string]status.VolumeLabels{
		"ns1/data": {PV: "pv-1", PVC: "data", Namespace: "ns1"},
		"ns2/data": {PV: "pv-2", PVC: "data", Namespace: "ns2"},
		"old":      {PV: "pv-old", PVC: "old", Namespace: "ns1"},
		"free":     {PV: "pv-free"},
	})

	for _, name := range []string{"pv-1", "pv-old", "pv-free"} {
		f.deletePV(t, name)
	}
	f.sync(t)
	f.wantLabels(t, map[string]status.VolumeLabels{"ns2/data": {PV: "pv-2", PVC: "data", Namespace: "ns2"}})
}

// The dashboard's order: a direct mapping before a basename one, then name. A
// basename mapping names the directory only when nothing else does.
func TestVolumeLabels_SeveralPVsOnOneDirectory(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.createPV(t, claimedPV("a-guess", "/elsewhere/mixed", "t", "guess"))
	f.createPV(t, claimedPV("c-direct", "/exports/mixed", "t", "c"))
	f.createPV(t, claimedPV("b-direct", "/exports/mixed", "t", "b"))
	f.createPV(t, claimedPV("lone-guess", "/elsewhere/lone", "t", "lone"))
	f.createPV(t, claimedPV("guess-1", "/x/two", "t", "one"))
	f.createPV(t, claimedPV("guess-2", "/y/two", "t", "two"))
	f.sync(t)
	f.wantLabels(t, map[string]status.VolumeLabels{
		"mixed": {PV: "b-direct", PVC: "b", Namespace: "t"},
		"lone":  {PV: "lone-guess", PVC: "lone", Namespace: "t"},
	})
}

func TestVolumeLabels_UnfinishedSyncKeepsTheLast(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "good")
	f.sync(t)
	want := map[string]status.VolumeLabels{"good": {PV: "good", PVC: "good-claim", Namespace: "default"}}

	f.addPV(t, "late", "late", 2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.a.syncAllQuotas(ctx); err != nil {
		t.Fatal(err)
	}
	f.wantLabels(t, want)

	f.client.PrependReactor("list", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("api down")
	})
	if err := f.a.syncAllQuotas(context.Background()); err == nil {
		t.Fatal("sync succeeded without a PV list")
	}
	f.wantLabels(t, want)
}
