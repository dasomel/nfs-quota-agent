package agent

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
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
	f.createPV(t, released(claimedPV("pv-old", "/exports/old", "ns1", "old")))
	unclaimed := newBoundPV("pv-free", "/exports/free", 2)
	unclaimed.Spec.ClaimRef = nil
	f.createPV(t, unclaimed)
	// Neither a PV that is not NFS nor one outside the export names a directory.
	local := claimedPV("pv-local", "", "ns1", "local")
	local.Spec.NFS = nil
	f.createPV(t, local)
	f.createPV(t, claimedPV("pv-out", "/exports/../../out", "ns1", "out"))
	f.mkdir(t, "ns1/data", "ns2/data", "old", "free")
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

// A direct mapping before a basename one, then name. A
// basename mapping names the directory only when nothing else does.
func TestVolumeLabels_SeveralPVsOnOneDirectory(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.createPV(t, claimedPV("a-guess", "/elsewhere/mixed", "t", "guess"))
	f.createPV(t, claimedPV("c-direct", "/exports/mixed", "t", "c"))
	f.createPV(t, claimedPV("b-direct", "/exports/mixed", "t", "b"))
	f.createPV(t, claimedPV("lone-guess", "/elsewhere/lone", "t", "lone"))
	f.createPV(t, claimedPV("guess-1", "/x/two", "t", "one"))
	f.createPV(t, claimedPV("guess-2", "/y/two", "t", "two"))
	// Listed after both: a released PV does not undo their ambiguity.
	f.createPV(t, released(claimedPV("guess-3", "/z/two", "t", "three")))
	f.mkdir(t, "mixed", "lone", "two")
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

func released(pv *v1.PersistentVolume) *v1.PersistentVolume {
	pv.Status.Phase = v1.VolumeReleased
	return pv
}

// provisioned marks pv as this agent's where processAllNFS is off.
func (f *enforceFixture) provisioned(pv *v1.PersistentVolume) *v1.PersistentVolume {
	pv.Annotations = map[string]string{"pv.kubernetes.io/provisioned-by": f.a.provisionerName}
	return pv
}

func (f *enforceFixture) mkdir(t *testing.T, rels ...string) {
	t.Helper()
	for _, rel := range rels {
		if err := os.MkdirAll(filepath.Join(f.a.nfsBasePath, rel), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}

// A directory re-used by a new claim belongs to that claim, whatever the names
// of the two PVs sort like.
func TestVolumeLabels_BoundBeforeReleased(t *testing.T) {
	for _, tc := range []struct{ old, new, nfsPath string }{
		{"a-old", "b-new", "/exports/reused"},
		{"b-old", "a-new", "/exports/reused"},
		// Two basename mappings are one guess per phase, not two among both.
		{"a-old", "b-new", "/elsewhere/reused"},
	} {
		f := newEnforceFixture(t, quota.FSTypeXFS)
		f.mkdir(t, "reused")
		f.createPV(t, released(claimedPV(tc.old, tc.nfsPath, "tenant-old", "old")))
		f.createPV(t, claimedPV(tc.new, tc.nfsPath, "tenant-new", "new"))
		f.sync(t)
		f.wantLabels(t, map[string]status.VolumeLabels{"reused": {PV: tc.new, PVC: "new", Namespace: "tenant-new"}})
	}
}

// Until something else uses the directory, the data is still the released
// claim's.
func TestVolumeLabels_ReleasedAlone(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.mkdir(t, "kept")
	f.createPV(t, released(claimedPV("pv-old", "/exports/kept", "tenant-old", "old")))
	f.sync(t)
	f.wantLabels(t, map[string]status.VolumeLabels{"kept": {PV: "pv-old", PVC: "old", Namespace: "tenant-old"}})
}

// A PV the agent would not limit names nothing, and does not displace one it
// does limit.
func TestVolumeLabels_OnlyThisAgentsVolumes(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.a.SetProcessAllNFS(false)
	f.mkdir(t, "static", "media", "shared", "reused", "team/vol")
	if err := os.Symlink("static", filepath.Join(f.a.nfsBasePath, "link")); err != nil {
		t.Fatal(err)
	}

	f.createPV(t, claimedPV("unmanaged", "/exports/static", "t", "static"))
	f.createPV(t, claimedPV("other-nas", "/volume1/media", "t", "media"))
	f.createPV(t, claimedPV("a-unmanaged", "/exports/shared", "t", "theirs"))
	f.createPV(t, f.provisioned(claimedPV("b-managed", "/exports/shared", "t", "ours")))
	// The released claim's directory is in use by a volume of somebody else.
	f.createPV(t, f.provisioned(released(claimedPV("pv-old", "/exports/reused", "t", "old"))))
	f.createPV(t, claimedPV("pv-static-new", "/exports/reused", "t", "new"))
	// Refused by the path guards: a link, and a directory above another volume.
	f.createPV(t, f.provisioned(claimedPV("pv-link", "/exports/link", "t", "link")))
	f.createPV(t, f.provisioned(claimedPV("pv-team", "/exports/team", "t", "team")))
	f.createPV(t, f.provisioned(claimedPV("pv-vol", "/exports/team/vol", "t", "vol")))
	f.sync(t)
	f.wantLabels(t, map[string]status.VolumeLabels{
		"shared":   {PV: "b-managed", PVC: "ours", Namespace: "t"},
		"team/vol": {PV: "pv-vol", PVC: "vol", Namespace: "t"},
	})
}

// A basename mapping that a StorageClass policy rejects is not limited, so it
// names nothing.
func TestVolumeLabels_PolicyRejectedMapping(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.mkdir(t, "crafted")
	policy := gi1MaxPolicy("default", "bound")
	policy.Spec.Selector.StorageClassNames = []string{"nfs-csi"}
	f.a.SetDynamicClient(newFakeQuotaPolicyClient(t, policy))
	f.a.SetQuotaPolicyEnabled(true)
	pv := claimedPV("pv-crafted", "/elsewhere/crafted", "default", "crafted")
	pv.Spec.StorageClassName = "nfs-csi"
	f.createPV(t, pv)
	f.sync(t)
	f.wantCounts(t, 0, 0, map[string]int{v1alpha1.ReasonStorageClassBindingPathFallbackRejected: 1})
	f.wantLabels(t, map[string]status.VolumeLabels{})
}

// A pre-bound Available PV does not take the directory from the Released claim
// whose data it holds, whichever is listed first.
func TestVolumeLabels_ReleasedBeforeOtherPhases(t *testing.T) {
	for _, tc := range []struct{ old, next string }{{"a-old", "b-next"}, {"b-old", "a-next"}} {
		f := newEnforceFixture(t, quota.FSTypeXFS)
		f.mkdir(t, "reused")
		next := claimedPV(tc.next, "/exports/reused", "tenant-new", "new")
		next.Status.Phase = v1.VolumeAvailable
		f.createPV(t, next)
		f.createPV(t, released(claimedPV(tc.old, "/exports/reused", "tenant-old", "old")))
		f.sync(t)
		f.wantLabels(t, map[string]status.VolumeLabels{"reused": {PV: tc.old, PVC: "old", Namespace: "tenant-old"}})
	}
}

// The StorageClass rejection of a basename mapping does not end with the claim:
// the Released PV was never limited there.
func TestVolumeLabels_PolicyRejectedMappingReleased(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.mkdir(t, "crafted", "plain", "direct")
	policy := gi1MaxPolicy("default", "bound")
	policy.Spec.Selector.StorageClassNames = []string{"nfs-csi"}
	f.a.SetDynamicClient(newFakeQuotaPolicyClient(t, policy))
	f.a.SetQuotaPolicyEnabled(true)
	pv := released(claimedPV("pv-crafted", "/elsewhere/crafted", "default", "crafted"))
	pv.Spec.StorageClassName = "nfs-csi"
	f.createPV(t, pv)
	// A class no policy binds keeps the released name on its basename mapping.
	f.createPV(t, released(claimedPV("pv-plain", "/elsewhere/plain", "default", "plain")))
	// The policy refuses only basename mappings.
	direct := released(claimedPV("pv-direct", "/exports/direct", "default", "direct"))
	direct.Spec.StorageClassName = "nfs-csi"
	f.createPV(t, direct)
	f.sync(t)
	f.wantLabels(t, map[string]status.VolumeLabels{
		"plain":  {PV: "pv-plain", PVC: "plain", Namespace: "default"},
		"direct": {PV: "pv-direct", PVC: "direct", Namespace: "default"},
	})
}
