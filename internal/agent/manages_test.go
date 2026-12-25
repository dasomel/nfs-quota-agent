package agent

import (
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestManagesPV(t *testing.T) {
	native := &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{"pv.kubernetes.io/provisioned-by": "mine"}},
		Spec:       v1.PersistentVolumeSpec{PersistentVolumeSource: v1.PersistentVolumeSource{NFS: &v1.NFSVolumeSource{}}},
	}
	for _, tc := range []struct {
		name string
		all  bool
		want bool
	}{{"mine", false, true}, {"other", false, false}, {"other", true, true}} {
		if got := ManagesPV(native, tc.name, tc.all); got != tc.want {
			t.Errorf("%+v: %v", tc, got)
		}
	}
	if ManagesPV(&v1.PersistentVolume{}, "mine", true) {
		t.Error("a PV without NFS is managed")
	}
}
