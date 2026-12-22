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
	"slices"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

var annotationReasons = []string{
	v1alpha1.ReasonEnforcementFailed,
	v1alpha1.ReasonFilesystemUnavailable,
	v1alpha1.ReasonProjectIDExhausted,
	v1alpha1.ReasonUnsafeShrinkRejected,
	v1alpha1.ReasonStorageClassBindingPathFallbackRejected,
	"LimitsNotEnforced",
	"PolicyUnavailable",
}

// watchFailedWrites checks every PV update that says failed, not only the
// final state.
func watchFailedWrites(t *testing.T, f *enforceFixture) {
	f.client.PrependReactor("update", "persistentvolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pv := action.(k8stesting.UpdateAction).GetObject().(*v1.PersistentVolume)
		if pv.Annotations[AnnotationQuotaStatus] == QuotaStatusFailed && !slices.Contains(annotationReasons, pv.Annotations[AnnotationQuotaStatusReason]) {
			t.Errorf("failed written with reason %q", pv.Annotations[AnnotationQuotaStatusReason])
		}
		return false, nil, nil
	})
}

func (f *enforceFixture) wantStatus(t *testing.T, status, reason string) {
	t.Helper()
	got := f.pv(t, "pv1").Annotations
	if _, has := got[AnnotationQuotaStatusReason]; got[AnnotationQuotaStatus] != status || got[AnnotationQuotaStatusReason] != reason || has != (reason != "") {
		t.Errorf("status = %q reason = %q, want %q %q", got[AnnotationQuotaStatus], got[AnnotationQuotaStatusReason], status, reason)
	}
}

func (f *enforceFixture) resize(t *testing.T, gi int64) {
	t.Helper()
	pv := f.pv(t, "pv1")
	pv.Spec.Capacity = v1.ResourceList{v1.ResourceStorage: *resource.NewQuantity(gi<<30, resource.BinarySI)}
	if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// failOn makes the quota command containing substr fail while *on is true.
func (f *enforceFixture) failOn(substr string, on *bool, out string, err error) {
	inner := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if *on && name == "xfs_quota" && strings.Contains(strings.Join(args, " "), substr) {
			return []byte(out), err
		}
		return inner(name, args...)
	}
}

func (f *enforceFixture) apiCalls() int { return len(f.client.Actions()) }

func TestStatusReason_EachCause(t *testing.T) {
	ensure := func(f *enforceFixture, t *testing.T) { _ = f.a.ensureQuota(context.Background(), f.pv(t, "pv1"), 0) }
	tests := map[string]struct {
		reason string
		fail   func(f *enforceFixture, t *testing.T)
	}{
		"limits not enforced": {"LimitsNotEnforced", func(f *enforceFixture, t *testing.T) {
			f.set(enforceOff)
			f.sync(t)
		}},
		"directory missing": {v1alpha1.ReasonFilesystemUnavailable, func(f *enforceFixture, t *testing.T) {
			f.sync(t)
			if err := os.Remove(filepath.Join(f.a.nfsBasePath, "pv1")); err != nil {
				t.Fatal(err)
			}
			f.sync(t)
		}},
		"project IDs exhausted": {v1alpha1.ReasonProjectIDExhausted, func(f *enforceFixture, t *testing.T) {
			id := f.a.hashProjectName(f.a.getProjectName(f.pv(t, "pv1")))
			for i := range uint32(maxProjectIDProbe) {
				f.a.knownProjectIDs[id+i] = "someone-else"
			}
			ensure(f, t)
		}},
		"unsafe shrink": {v1alpha1.ReasonUnsafeShrinkRejected, func(f *enforceFixture, t *testing.T) {
			f.sync(t)
			f.state.setUsedBytes(3 << 29)
			f.resize(t, 1)
			f.sync(t)
		}},
		"path fallback": {v1alpha1.ReasonStorageClassBindingPathFallbackRejected, func(f *enforceFixture, t *testing.T) {
			pv := f.pv(t, "pv1")
			pv.Spec.NFS.Path = "/elsewhere/pv1"
			pa := &policyAttempt{winner: &v1alpha1.QuotaPolicy{Spec: v1alpha1.QuotaPolicySpec{
				Selector: v1alpha1.QuotaPolicySelector{StorageClassNames: []string{"fast"}}}}}
			_ = f.a.ensureQuotaWith(context.Background(), pv, 0, pa)
		}},
		"apply fails": {v1alpha1.ReasonEnforcementFailed, func(f *enforceFixture, t *testing.T) {
			on := true
			f.failOn("limit -p", &on, "boom /secret/path", errors.New("exit status 1"))
			ensure(f, t)
		}},
		"read-back fails": {v1alpha1.ReasonEnforcementFailed, func(f *enforceFixture, t *testing.T) {
			on := true
			f.failOn("report -p", &on, "", nil)
			ensure(f, t)
		}},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
			watchFailedWrites(t, f)
			tc.fail(f, t)
			f.wantStatus(t, QuotaStatusFailed, tc.reason)
		})
	}
}

func TestStatusReason_RemovedOnApplied(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
	f.set(enforceOff)
	f.sync(t)
	f.set(enforceOn)
	f.sync(t)
	f.wantStatus(t, QuotaStatusApplied, "")
}

// Going back to the size already enforced must clear a rejection, and only
// that: a still-rejected size stays failed.
func TestStatusReason_RevertedShrinkBecomesApplied(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
	f.sync(t)
	applied := f.applyCalls()
	f.state.setUsedBytes(3 << 29)
	f.resize(t, 1)
	f.sync(t)
	calls := f.apiCalls()
	f.sync(t)
	f.wantStatus(t, QuotaStatusFailed, v1alpha1.ReasonUnsafeShrinkRejected)
	// The pass lists once; wantStatus above reads once.
	if got := f.apiCalls() - calls; got != 2 {
		t.Errorf("API calls for an unchanged rejection = %d, want 2", got)
	}

	f.resize(t, 2)
	f.sync(t)
	f.wantStatus(t, QuotaStatusApplied, "")
	if f.applyCalls() != applied {
		t.Errorf("reverting a rejected shrink re-applied the quota")
	}
}

// A failed apply or read-back leaves the limit on disk unknown, so going back
// applies again instead of trusting the cache.
func TestStatusReason_RevertAfterFailedResizeReapplies(t *testing.T) {
	for _, step := range []string{"limit -p", "report -p"} {
		t.Run(step, func(t *testing.T) {
			f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
			on := false
			f.failOn(step, &on, "", map[string]error{"limit -p": errors.New("exit status 1")}[step])
			f.sync(t)
			applied := f.applyCalls()
			on = true
			f.resize(t, 4)
			f.sync(t)
			f.wantStatus(t, QuotaStatusFailed, v1alpha1.ReasonEnforcementFailed)
			on = false
			before := f.applyCalls()
			f.resize(t, 2)
			f.sync(t)
			f.wantStatus(t, QuotaStatusApplied, "")
			if got := f.applyCalls() - before; got != applied {
				t.Errorf("apply calls after revert = %d, want %d", got, applied)
			}
		})
	}
}

func TestStatusReason_NotEnforcedCorrectsReasonOnce(t *testing.T) {
	for name, old := range map[string]string{"older version wrote none": "", "different cause": v1alpha1.ReasonEnforcementFailed} {
		t.Run(name, func(t *testing.T) {
			f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
			pv := f.pv(t, "pv1")
			pv.Annotations = map[string]string{AnnotationQuotaStatus: QuotaStatusFailed}
			if old != "" {
				pv.Annotations[AnnotationQuotaStatusReason] = old
			}
			if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			f.set(enforceOff)
			f.sync(t)
			f.wantStatus(t, QuotaStatusFailed, "LimitsNotEnforced")
			updates := f.pvUpdates()
			f.sync(t)
			if f.pvUpdates() != updates {
				t.Errorf("rewritten on an unchanged pass")
			}
		})
	}
}

// A PV this process applied, marked failed by an older version, gets its
// reason when the directory turns out to be gone.
func TestStatusReason_MissingDirectoryFillsOwnFailedPV(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
	f.sync(t)
	pv := f.pv(t, "pv1")
	pv.Annotations[AnnotationQuotaStatus] = QuotaStatusFailed
	if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(f.a.nfsBasePath, "pv1")); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	f.wantStatus(t, QuotaStatusFailed, v1alpha1.ReasonFilesystemUnavailable)
}

// A failed write can still have reached the PV when only the reply was lost, so
// going back to the enforced size must write applied again.
func TestStatusReason_LostReplyDoesNotLeaveFailed(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
	f.sync(t)
	f.state.setUsedBytes(3 << 29)
	f.resize(t, 1)
	lost := false
	f.client.PrependReactor("update", "persistentvolumes", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if lost {
			return false, nil, nil
		}
		lost = true
		obj := action.(k8stesting.UpdateAction).GetObject()
		if err := f.client.Tracker().Update(v1.SchemeGroupVersion.WithResource("persistentvolumes"), obj, ""); err != nil {
			t.Error(err)
		}
		return true, nil, errors.New("simulated timeout")
	})
	f.sync(t)
	f.wantStatus(t, QuotaStatusFailed, v1alpha1.ReasonUnsafeShrinkRejected)
	f.resize(t, 2)
	f.sync(t)
	f.wantStatus(t, QuotaStatusApplied, "")
}

// A queued PV object can be older than the PV: it may still say failed after a
// later attempt wrote applied.
func TestStatusReason_StaleObjectDoesNotHideFailure(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
	fail := true
	f.failOn("limit -p", &fail, "", errors.New("simulated failure"))
	_ = f.a.ensureQuota(context.Background(), f.pv(t, "pv1"), 0)
	f.wantStatus(t, QuotaStatusFailed, v1alpha1.ReasonEnforcementFailed)
	stale := f.pv(t, "pv1")

	fail = false
	f.sync(t)
	f.wantStatus(t, QuotaStatusApplied, "")

	fail = true
	stale.Spec.Capacity = v1.ResourceList{v1.ResourceStorage: *resource.NewQuantity(3<<30, resource.BinarySI)}
	_ = f.a.ensureQuota(context.Background(), stale, 0)
	f.wantStatus(t, QuotaStatusFailed, v1alpha1.ReasonEnforcementFailed)
}

// An older agent after a rollback writes applied and leaves the reason behind;
// the same cause must still be written as failed.
func TestStatusReason_StaleReasonDoesNotHideFailure(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
	pv := f.pv(t, "pv1")
	pv.Annotations = map[string]string{AnnotationQuotaStatus: QuotaStatusApplied, AnnotationQuotaStatusReason: "LimitsNotEnforced"}
	if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.set(enforceOff)
	f.sync(t)
	f.wantStatus(t, QuotaStatusFailed, "LimitsNotEnforced")
}
