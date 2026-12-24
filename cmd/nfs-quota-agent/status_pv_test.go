package main

import (
	"context"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/status"
)

func TestListPVStatuses(t *testing.T) {
	pv := func(name, path, st, reason string) *v1.PersistentVolume {
		return &v1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: name, Annotations: map[string]string{
				"nfs.io/quota-status": st, "nfs.io/quota-status-reason": reason,
				"nfs.io/enforced-limit-bytes": "1024",
			}},
			Spec: v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{
				NFS: &v1.NFSVolumeSource{Path: path}}},
		}
	}
	got, err := listPVStatuses(context.Background(), fake.NewSimpleClientset(
		pv("a-fallback", "/other/pvc", "failed", "EnforcementFailed"),
		pv("b-direct", "/data/pvc", "applied", ""),
		pv("c-out", "/data/../etc", "failed", ""),
	), "/data", "/export")
	if err != nil {
		t.Fatal(err)
	}
	want := []status.PVStatus{
		{PVName: "b-direct", Path: "/export/pvc", EnforcedBytes: 1024},
		{PVName: "c-out", Failed: true, EnforcedBytes: 1024},
		{PVName: "a-fallback", Path: "/export/pvc", Failed: true, Reason: "EnforcementFailed", EnforcedBytes: 1024},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// Outside a cluster and without --kubeconfig, status prints what it did before.
func TestPVStatusesUnavailableWithoutCluster(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	if got := statusPVs("", "/data", "/export"); got != nil {
		t.Errorf("got %+v", got)
	}
}
