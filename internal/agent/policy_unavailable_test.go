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
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

const oneGi = int64(1) << 30

type policyHarness struct {
	*enforceFixture
	dyn                    *dynamicfake.FakeDynamicClient
	failPolicies, failPVCs bool
}

func maxPolicy(limit int64) *v1alpha1.QuotaPolicy {
	return &v1alpha1.QuotaPolicy{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "cap", Generation: 1},
		Spec:       v1alpha1.QuotaPolicySpec{MaxQuota: resource.NewQuantity(limit, resource.BinarySI), EnforceMax: true},
	}
}

func selectorPolicy(limit int64) *v1alpha1.QuotaPolicy {
	p := maxPolicy(limit)
	p.Spec.Selector.LabelSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"tier": "a"}}
	return p
}

// newPolicyHarness has one 2Gi PV, pv1, whose claim is labelled tier=a.
func newPolicyHarness(t *testing.T, policies ...*v1alpha1.QuotaPolicy) *policyHarness {
	t.Helper()
	h := &policyHarness{enforceFixture: newEnforceFixture(t, quota.FSTypeXFS, "pv1"), dyn: newFakeQuotaPolicyClient(t, policies...)}
	pvc := &v1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "pv1-claim", Labels: map[string]string{"tier": "a"}}}
	if _, err := h.client.CoreV1().PersistentVolumeClaims("default").Create(context.Background(), pvc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	forbidden := func(fail *bool) k8stesting.ReactionFunc {
		return func(k8stesting.Action) (bool, runtime.Object, error) {
			if *fail {
				return true, nil, apierrors.NewForbidden(v1.Resource("x"), "", errors.New("denied"))
			}
			return false, nil, nil
		}
	}
	h.dyn.PrependReactor("list", "quotapolicies", forbidden(&h.failPolicies))
	h.client.PrependReactor("list", "persistentvolumeclaims", forbidden(&h.failPVCs))
	h.a.SetQuotaPolicyEnabled(true)
	h.a.SetQuotaPolicySingleWriter(true)
	h.a.SetDynamicClient(h.dyn)
	return h
}

// restart replaces the agent with a fresh process over the same disk and
// cluster, having read the on-disk quotas the way Run does.
func (h *policyHarness) restart(t *testing.T) {
	t.Helper()
	old := h.a
	h.a = NewQuotaAgent(h.client, old.nfsBasePath, "/exports", "example.com/nfs")
	h.a.SetProjectsFile(old.projectsFile)
	h.a.SetProjidFile(old.projidFile)
	h.a.SetStateDir(old.stateDir)
	h.a.fsType = old.fsType
	h.a.SetProcessAllNFS(true)
	h.a.SetQuotaPolicyEnabled(true)
	h.a.SetQuotaPolicySingleWriter(true)
	h.a.SetDynamicClient(h.dyn)
	h.a.primeAppliedQuotasFromDiskOnce()
}

func (h *policyHarness) limit(t *testing.T) int64 {
	t.Helper()
	h.state.mu.Lock()
	defer h.state.mu.Unlock()
	if len(h.state.applied) != 1 {
		t.Fatalf("applied = %v", h.state.applied)
	}
	for _, bytes := range h.state.applied {
		return bytes
	}
	return 0
}

func (h *policyHarness) want(t *testing.T, limit int64, status, reason string) {
	t.Helper()
	if got := h.limit(t); got != limit {
		t.Errorf("limit = %d, want %d", got, limit)
	}
	h.wantStatus(t, status, reason)
}

func (h *policyHarness) statusWrites() int {
	n := 0
	for _, a := range h.dyn.Actions() {
		if a.GetVerb() == "update" && a.GetSubresource() == "status" {
			n++
		}
	}
	return n
}

func (h *policyHarness) watchEvent(t *testing.T, q *pvReconcileQueue) {
	t.Helper()
	h.a.enqueueReconcile(q, h.pv(t, "pv1"))
	key, _ := q.queue.Get()
	q.process(context.Background(), key)
}

func TestPolicyUnavailable_FailedListKeepsTheLimit(t *testing.T) {
	minimum := maxPolicy(0)
	minimum.Spec = v1alpha1.QuotaPolicySpec{MinQuota: resource.NewQuantity(3*oneGi, resource.BinarySI)}
	for name, tc := range map[string]struct {
		policy *v1alpha1.QuotaPolicy
		fail   func(*policyHarness)
		want   int64
	}{
		"policy list, maximum": {maxPolicy(oneGi), func(h *policyHarness) { h.failPolicies = true }, oneGi},
		"policy list, minimum": {minimum, func(h *policyHarness) { h.failPolicies = true }, 3 * oneGi},
		"PVC list, selector":   {selectorPolicy(oneGi), func(h *policyHarness) { h.failPVCs = true }, oneGi},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t, tc.policy)
			h.sync(t)
			h.want(t, tc.want, QuotaStatusApplied, "")
			writes := h.statusWrites()

			tc.fail(h)
			h.sync(t)
			h.want(t, tc.want, QuotaStatusApplied, "")
			if h.statusWrites() != writes {
				t.Errorf("QuotaPolicy status written from stale data")
			}
			q := newPVReconcileQueue(h.a, 1)
			defer q.queue.ShutDown()
			h.watchEvent(t, q)
			h.want(t, tc.want, QuotaStatusApplied, "")

			// Usage above the limit must not be able to make a lift stick.
			h.state.setUsedBytes(tc.want + oneGi/2)
			h.failPolicies, h.failPVCs = false, false
			h.sync(t)
			h.want(t, tc.want, QuotaStatusApplied, "")
			if h.statusWrites() == writes {
				t.Errorf("QuotaPolicy status not written after recovery")
			}
		})
	}
}

func TestPolicyUnavailable_RestartDuringOutage(t *testing.T) {
	for name, tc := range map[string]struct {
		policy *v1alpha1.QuotaPolicy
		fail   func(*policyHarness)
	}{
		"policy list": {maxPolicy(oneGi), func(h *policyHarness) { h.failPolicies = true }},
		"PVC list":    {selectorPolicy(oneGi), func(h *policyHarness) { h.failPVCs = true }},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t, tc.policy)
			h.sync(t)
			decision := h.pv(t, "pv1").Annotations[AnnotationPolicyDecision]
			tc.fail(h)
			h.restart(t)

			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			applies := h.applyCalls()
			writes := h.statusWrites()
			h.sync(t)
			updates := h.pvUpdates()
			h.sync(t)

			h.want(t, oneGi, QuotaStatusFailed, "PolicyUnavailable")
			if h.applyCalls() != applies {
				t.Errorf("applied while the policy was unknown")
			}
			if h.pvUpdates() != updates {
				t.Errorf("PV rewritten on an unchanged pass")
			}
			if h.statusWrites() != writes {
				t.Errorf("QuotaPolicy status written without policies")
			}
			if n := strings.Count(logs.String(), "policy is unknown"); n != 1 {
				t.Errorf("warnings = %d, want 1:\n%s", n, logs.String())
			}
			if strings.Contains(logs.String(), "Failed to ensure quota") {
				t.Errorf("reported as an enforcement failure")
			}
			if got := h.pv(t, "pv1").Annotations[AnnotationPolicyDecision]; got != decision {
				t.Errorf("decision annotation = %q, want %q", got, decision)
			}

			h.failPolicies, h.failPVCs = false, false
			h.sync(t)
			h.want(t, oneGi, QuotaStatusApplied, "")
		})
	}
}

// Nothing to protect: the capacity already is the limit in force.
func TestPolicyUnavailable_CapacityEqualsLimit(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(4*oneGi))
	h.sync(t)
	decision := h.pv(t, "pv1").Annotations[AnnotationPolicyDecision]
	h.failPolicies = true
	h.restart(t)
	h.sync(t)
	h.want(t, 2*oneGi, QuotaStatusApplied, "")
	if got := h.pv(t, "pv1").Annotations[AnnotationPolicyDecision]; got != decision || got == "" {
		t.Errorf("decision annotation = %q, want %q", got, decision)
	}
}

// A permanent failure (no CRD access, no client) still limits new volumes.
func TestPolicyUnavailable_NewVolumeGetsItsCapacity(t *testing.T) {
	for name, breakIt := range map[string]func(*policyHarness){
		"list forbidden":    func(h *policyHarness) { h.failPolicies = true },
		"no dynamic client": func(h *policyHarness) { h.a.SetDynamicClient(nil) },
		"PVC list forbidden": func(h *policyHarness) {
			h.failPVCs = true
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t, selectorPolicy(oneGi))
			breakIt(h)
			h.sync(t)
			h.want(t, 2*oneGi, QuotaStatusApplied, "")
		})
	}
}

// Without the startup snapshot, or after a takeover, only the disk itself can
// say whether there is a limit.
func TestPolicyUnavailable_ReadsDiskWhenSnapshotCannotBeTrusted(t *testing.T) {
	for name, tc := range map[string]struct {
		prepare    func(*testing.T, *policyHarness)
		reportFail bool
	}{
		"not primed":        {func(_ *testing.T, h *policyHarness) { h.a.primed = false; clear(h.a.priorEnforcedFromDisk) }, false},
		"report unreadable": {func(_ *testing.T, h *policyHarness) { h.a.primed = false; clear(h.a.priorEnforcedFromDisk) }, true},
		"HA takeover": {func(t *testing.T, h *policyHarness) {
			marker := filepath.Join(t.TempDir(), "active")
			if err := os.WriteFile(marker, nil, 0o644); err != nil {
				t.Fatal(err)
			}
			h.a.SetHAActiveFile(marker)
			clear(h.a.priorEnforcedFromDisk)
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t, maxPolicy(oneGi))
			h.sync(t)
			h.failPolicies = true
			h.restart(t)
			tc.prepare(t, h)
			on := tc.reportFail
			h.failOn("report", &on, "", errors.New("exit status 1"))
			q := newPVReconcileQueue(h.a, 1)
			defer q.queue.ShutDown()
			h.watchEvent(t, q)
			h.want(t, oneGi, QuotaStatusFailed, "PolicyUnavailable")
		})
	}
}

func TestPolicyUnavailable_WatchBeforeFirstList(t *testing.T) {
	for name, class := range map[string]string{"no StorageClass": "", "StorageClass": "fast"} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t, maxPolicy(oneGi))
			h.sync(t)
			pv := h.pv(t, "pv1")
			pv.Spec.StorageClassName = class
			if _, err := h.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			h.failPolicies = true
			h.restart(t)
			q := newPVReconcileQueue(h.a, 1)
			defer q.queue.ShutDown()

			h.watchEvent(t, q)
			if class != "" {
				// Deferred until a list has been attempted.
				h.want(t, oneGi, QuotaStatusApplied, "")
				h.sync(t)
				h.watchEvent(t, q)
			}
			h.want(t, oneGi, QuotaStatusFailed, "PolicyUnavailable")
			if n := h.a.ReconcileRetryStats()[retryReasonApplyError]; n != 0 {
				t.Errorf("retried %d times", n)
			}
			if _, errs, _ := h.a.ReconcileStats(); errs != 0 {
				t.Errorf("counted %d enforcement errors", errs)
			}
		})
	}
}

// A StorageClass PV that is new gets its capacity even if policies can never
// be listed.
func TestPolicyUnavailable_DeferredNewVolumeIsNotStuck(t *testing.T) {
	h := newPolicyHarness(t)
	pv := h.pv(t, "pv1")
	pv.Spec.StorageClassName = "fast"
	h.failPolicies = true
	q := newPVReconcileQueue(h.a, 1)
	defer q.queue.ShutDown()
	h.a.beginQuotaPolicyCycle(context.Background())
	h.a.enqueueReconcile(q, pv)
	key, _ := q.queue.Get()
	q.process(context.Background(), key)
	h.want(t, 2*oneGi, QuotaStatusApplied, "")
}

// With the labels unreadable, what does not depend on them is still known.
func TestPolicyUnavailable_OnlyLabelDependentClaimsAreUnknown(t *testing.T) {
	byName := maxPolicy(oneGi)
	byName.Name = "byname"
	claimName := "pv1-claim"
	byName.Spec.Selector.PVCName = &claimName
	for name, tc := range map[string]struct {
		policies []*v1alpha1.QuotaPolicy
		want     int64
	}{
		"namespace-wide only": {[]*v1alpha1.QuotaPolicy{maxPolicy(oneGi)}, oneGi},
		"named claim":         {[]*v1alpha1.QuotaPolicy{byName, selectorPolicy(3 * oneGi)}, oneGi},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t, tc.policies...)
			h.failPVCs = true
			h.sync(t)
			h.want(t, tc.want, QuotaStatusApplied, "")
		})
	}
}

// A claim the last good listing never saw is unknown, not unmatched.
func TestPolicyUnavailable_ClaimMissingFromStaleLabels(t *testing.T) {
	h := newPolicyHarness(t, selectorPolicy(oneGi))
	h.sync(t)
	pv := h.pv(t, "pv1")
	pv.Spec.ClaimRef.Name = "newer-claim"
	if _, err := h.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.failPolicies = true
	h.sync(t)
	h.want(t, oneGi, QuotaStatusFailed, "PolicyUnavailable")
}

// The cache path: the same process that applied recovers the status.
func TestPolicyUnavailable_RecoversThroughTheCache(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.sync(t)
	if err := h.a.ensureQuotaWith(context.Background(), h.pv(t, "pv1"), 0, &policyAttempt{unknown: true}); !errors.Is(err, errPolicyUnavailable) {
		t.Fatalf("err = %v", err)
	}
	h.want(t, oneGi, QuotaStatusFailed, "PolicyUnavailable")
	h.sync(t)
	h.want(t, oneGi, QuotaStatusApplied, "")
	if got := h.pv(t, "pv1").Annotations[AnnotationEnforcedLimitBytes]; got != strconv.FormatInt(oneGi, 10) {
		t.Errorf("enforced = %s", got)
	}
}

// A node that does not hold the directory leaves the PV alone, and a standby
// writes nothing.
func TestPolicyUnavailable_OtherNodeAndStandbyWriteNothing(t *testing.T) {
	for name, prepare := range map[string]func(*testing.T, *policyHarness){
		"other node": func(t *testing.T, h *policyHarness) {
			if err := os.Remove(filepath.Join(h.a.nfsBasePath, "pv1")); err != nil {
				t.Fatal(err)
			}
		},
		"standby": func(t *testing.T, h *policyHarness) { h.a.SetHAActiveFile(filepath.Join(t.TempDir(), "absent")) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t, maxPolicy(oneGi))
			h.failPolicies = true
			prepare(t, h)
			h.sync(t)
			if h.pvUpdates() != 0 {
				t.Errorf("wrote to the PV")
			}
		})
	}
}

// Claims the watch path cannot resolve from a current snapshot are unknown,
// not unmatched, and a pass reads the limit report once for all of them.
func TestPolicyUnavailable_WatchWithStaleLabels(t *testing.T) {
	h := newPolicyHarness(t, selectorPolicy(oneGi))
	h.sync(t)
	pv := h.pv(t, "pv1")
	pv.Spec.ClaimRef.Name = "newer-claim"
	if _, err := h.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.failPolicies = true
	h.sync(t)
	if _, _, _, ready := h.a.resolveFromSnapshot(h.pv(t, "pv1")); ready {
		t.Errorf("a claim the stale labels lack was reported as known")
	}
}

func TestPolicyUnavailable_OneReportReadPerPass(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	if err := os.MkdirAll(filepath.Join(h.a.nfsBasePath, "pv2"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := h.client.CoreV1().PersistentVolumes().Create(context.Background(), newBoundPV("pv2", "/exports/pv2", 2), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.sync(t)
	h.failPolicies = true
	h.restart(t)
	marker := filepath.Join(t.TempDir(), "active")
	if err := os.WriteFile(marker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	h.a.SetHAActiveFile(marker)
	before := countReportCalls(h.runner.callsSnapshot())
	h.sync(t)
	if got := countReportCalls(h.runner.callsSnapshot()) - before; got != 1 {
		t.Errorf("report read %d times in one pass", got)
	}
}

// After a good list the snapshot is current again: a claim it lacks is new and
// unlabelled, not unknown.
func TestPolicyUnavailable_RecoveryMakesTheSnapshotCurrent(t *testing.T) {
	h := newPolicyHarness(t, selectorPolicy(oneGi))
	h.failPolicies = true
	h.sync(t)
	h.failPolicies = false
	h.sync(t)
	pv := h.pv(t, "pv1")
	pv.Spec.ClaimRef.Name = "newer-claim"
	if _, _, _, ready := h.a.resolveFromSnapshot(pv); !ready {
		t.Errorf("unknown against a current snapshot")
	}
}

// A policy that would win if the labels did not matter is still a guess.
func TestPolicyUnavailable_UnknownClaimGetsNoGuessedLimit(t *testing.T) {
	selected := selectorPolicy(3 * oneGi)
	selected.Name = "selected"
	h := newPolicyHarness(t, maxPolicy(oneGi), selected)
	h.failPVCs = true
	h.sync(t)
	h.want(t, 2*oneGi, QuotaStatusApplied, "")
}

func TestPolicyUnavailable_WarnsOncePerOutage(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.sync(t)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	attempt := func() {
		_ = h.a.ensureQuotaWith(context.Background(), h.pv(t, "pv1"), 0, &policyAttempt{unknown: true})
	}
	warnings := func() int { return strings.Count(logs.String(), "policy is unknown") }

	attempt()
	attempt()
	h.sync(t)
	attempt()
	if n := warnings(); n != 2 {
		t.Errorf("warnings = %d, want one per outage", n)
	}

	// A PV deleted and re-created under the same name starts over.
	pvs := h.client.CoreV1().PersistentVolumes()
	pv := h.pv(t, "pv1")
	if err := pvs.Delete(context.Background(), "pv1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	h.sync(t)
	pv.ResourceVersion = ""
	if _, err := pvs.Create(context.Background(), pv, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.a.primed = false
	attempt()
	if n := warnings(); n != 3 {
		t.Errorf("warnings = %d, want 3", n)
	}
}
