package doctor

import (
	"errors"
	"testing"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func serverPathFixture(t *testing.T, paths ...string) *fixture {
	f := newFixture(t, "xfs")
	f.mkdir("export/a")
	f.mkdir("export/b")
	for i, p := range paths {
		f.objects = append(f.objects, pv(string(rune('p'+i)), p))
	}
	return f
}

func TestServerPath(t *testing.T) {
	for _, tc := range []struct {
		paths   []string
		status  Status
		finding string
	}{
		{[]string{"/data/a", "/data/b"}, OK, "2 directly"},
		{[]string{"/data/a", "/other/b"}, Warn, "1 by last path element"},
		{[]string{"/data/a", "/data/gone"}, Warn, "1 with no directory"},
		{[]string{"/other/a", "/other/b", "/data/a"}, Fail, "2 by last path element"},
		{[]string{"/data/x", "/data/y", "/data/a"}, Fail, "2 with no directory"},
		{nil, Skipped, "no Bound PV"},
	} {
		r := serverPathFixture(t, tc.paths...).run()
		want(t, r, "server-path", tc.status, tc.finding)
		if tc.paths != nil {
			want(t, r, "server-path", tc.status, "nfsExport.hostPath", "/data of /dev/sdb1")
		}
	}
}

func TestServerPathOnlyCountsTheAgentsBoundPVs(t *testing.T) {
	f := serverPathFixture(t, "/data/a")
	released, foreign := pv("released", "/data/gone"), pv("foreign", "/data/gone2")
	released.Status.Phase = v1.VolumeReleased
	foreign.Annotations = nil
	f.objects = append(f.objects, released, foreign)
	want(t, f.run(), "server-path", OK, "1 Bound")

	f.opts.ProcessAllNFS, f.client = true, nil
	want(t, f.run(), "server-path", Warn, "2 Bound", "1 with no directory")

	f = serverPathFixture(t, "/data/a")
	f.opts.ProvisionerName = "wrong"
	want(t, f.run(), "server-path", Warn, "none of them is this agent's")
}

func TestClusterUnavailable(t *testing.T) {
	f := newFixture(t, "xfs")
	f.env.Client = func() (kubernetes.Interface, error) { return nil, errors.New("not in a cluster") }
	r := f.run()
	want(t, r, "server-path", Skipped, "not in a cluster")
	c := want(t, r, "node-label", Skipped, "not in a cluster")
	if c.Fix == nil || !contains(*c.Fix, "kubectl get node") || !contains(*c.Fix, "--show-labels") {
		t.Error("no command", c.Fix)
	}
	if r.Failed() {
		t.Error("an unreachable API failed the run")
	}

	f = newFixture(t, "xfs")
	f.client = fake.NewClientset()
	f.client.PrependReactor("*", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "x"}, "", errors.New("denied"))
	})
	r = f.run()
	want(t, r, "server-path", Skipped, "forbidden")
	want(t, r, "node-label", Skipped, "forbidden")
}

func TestNodeLabel(t *testing.T) {
	for _, tc := range []struct {
		labels map[string]string
		status Status
	}{
		{map[string]string{"nfs-server": "true"}, OK},
		{map[string]string{"nfs-server": "false"}, Warn},
		{nil, Warn},
	} {
		f := newFixture(t, "xfs")
		f.objects = append(f.objects, &v1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a", Labels: tc.labels}})
		want(t, f.run(), "node-label", tc.status, "node-a")
	}
	want(t, newFixture(t, "xfs").run(), "node-label", Skipped, "node-a")
}
