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
	"math"
	"os"
	"path/filepath"
	"slices"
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
	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/quotapolicy"
	"github.com/dasomel/nfs-quota-agent/internal/ui"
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
			// The limit in force is re-applied once, unchanged, to bind the
			// directory.
			if got := h.applyCalls() - applies; got != 2 {
				t.Errorf("apply commands = %d, want one re-application", got)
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
	full := func() (n int) {
		for _, c := range h.runner.callsSnapshot() {
			if strings.Contains(strings.Join(c.args, " "), "report") && !strings.Contains(strings.Join(c.args, " "), " -L ") {
				n++
			}
		}
		return n
	}
	before := full()
	h.sync(t)
	if got := full() - before; got != 1 {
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
	// The namespace-wide policy is the best that is known without labels.
	h.want(t, oneGi, QuotaStatusApplied, "")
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

func (h *policyHarness) updatePV(t *testing.T, change func(*v1.PersistentVolume)) {
	t.Helper()
	pv := h.pv(t, "pv1")
	change(pv)
	if _, err := h.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// releaseAndRebind drops the cache entry and binds the PV to a claim the last
// good PVC listing never saw.
func (h *policyHarness) releaseAndRebind(t *testing.T) {
	t.Helper()
	h.updatePV(t, func(pv *v1.PersistentVolume) { pv.Status.Phase = v1.VolumeReleased })
	h.sync(t)
	h.updatePV(t, func(pv *v1.PersistentVolume) {
		pv.Status.Phase = v1.VolumeBound
		pv.Spec.ClaimRef.Name = "newer-claim"
	})
}

func (h *policyHarness) replacePV(t *testing.T, between func()) {
	t.Helper()
	pvs := h.client.CoreV1().PersistentVolumes()
	if err := pvs.Delete(context.Background(), "pv1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	between()
	if _, err := pvs.Create(context.Background(), newBoundPV("pv1", "/exports/pv1", 2), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (h *policyHarness) noAppliedWrites(t *testing.T) {
	h.client.PrependReactor("update", "persistentvolumes", func(a k8stesting.Action) (bool, runtime.Object, error) {
		if pv := a.(k8stesting.UpdateAction).GetObject().(*v1.PersistentVolume); pv.Annotations[AnnotationQuotaStatus] == QuotaStatusApplied {
			t.Errorf("applied written")
		}
		return false, nil, nil
	})
}

// The directory is gone for good: the new volume at its path has no limit and
// gets one. Cleanup leaves the kernel's limit behind, so on a node left with
// no mappings at all that leftover cannot be told from a lost mapping.
func TestPolicyUnavailable_PathReusedAfterOrphanRemoval(t *testing.T) {
	for name, otherVolumes := range map[string]bool{"node with other volumes": true, "only volume": false} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t, maxPolicy(oneGi))
			if otherVolumes {
				for path, line := range map[string]string{h.a.projectsFile: "7:/elsewhere\n", h.a.projidFile: "other:7\n"} {
					if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
						t.Fatal(err)
					}
				}
			}
			h.sync(t)
			h.failPolicies = true
			dir := filepath.Join(h.a.nfsBasePath, "pv1")
			h.replacePV(t, func() {
				h.restart(t)
				if err := h.a.RemoveOrphan(ui.OrphanInfo{Path: dir, DirName: "pv1"}); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(dir, 0o755); err != nil {
					t.Fatal(err)
				}
			})
			applies := h.applyCalls()
			h.sync(t)
			if !otherVolumes {
				h.wantStatus(t, QuotaStatusFailed, "PolicyUnavailable")
				return
			}
			h.want(t, 2*oneGi, QuotaStatusApplied, "")
			if h.applyCalls() == applies {
				t.Errorf("new volume left without a limit")
			}
		})
	}
}

// The directory was recreated behind the agent: the mappings still name the
// limit, but only applying binds the new directory to it.
func TestPolicyUnavailable_RecreatedDirectoryIsBoundAgain(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.sync(t)
	h.failPolicies = true
	h.replacePV(t, func() { h.restart(t) })
	h.noAppliedWrites(t)
	applies := h.applyCalls()
	h.sync(t)
	h.want(t, oneGi, QuotaStatusFailed, "PolicyUnavailable")
	if got := h.applyCalls() - applies; got != 2 {
		t.Errorf("apply commands = %d, want the project setup and the limit", got)
	}
	h.sync(t)
	if got := h.applyCalls() - applies; got != 2 {
		t.Errorf("applied again on an unchanged pass: %d", got)
	}
}

func TestPolicyUnavailable_ReboundPVKeepsItsLimit(t *testing.T) {
	t.Run("not raised", func(t *testing.T) {
		h := newPolicyHarness(t, selectorPolicy(oneGi))
		writeEmptyProjectMappings(t, h.a)
		h.restart(t) // the startup snapshot predates the limit
		h.sync(t)
		h.releaseAndRebind(t)
		h.failPVCs = true
		h.sync(t)
		h.want(t, oneGi, QuotaStatusFailed, "PolicyUnavailable")
	})
	t.Run("not lowered past usage", func(t *testing.T) {
		minimum := selectorPolicy(0)
		minimum.Spec.MaxQuota, minimum.Spec.EnforceMax = nil, false
		minimum.Spec.MinQuota = resource.NewQuantity(3*oneGi, resource.BinarySI)
		h := newPolicyHarness(t, minimum)
		h.failPolicies = true
		h.sync(t)
		h.restart(t) // the startup snapshot says 2Gi
		h.failPolicies = false
		h.sync(t)
		h.state.setUsedBytes(5 * oneGi / 2)
		h.releaseAndRebind(t)
		h.failPVCs = true
		h.sync(t)
		h.want(t, 3*oneGi, QuotaStatusFailed, "PolicyUnavailable")
	})
}

func TestPolicyUnavailable_LimitAboveCapacityAfterRestart(t *testing.T) {
	minimum := maxPolicy(0)
	minimum.Spec = v1alpha1.QuotaPolicySpec{MinQuota: resource.NewQuantity(3*oneGi, resource.BinarySI)}
	h := newPolicyHarness(t, minimum)
	h.sync(t)
	h.state.setUsedBytes(5 * oneGi / 2)
	h.failPolicies = true
	h.restart(t)
	h.sync(t)
	h.want(t, 3*oneGi, QuotaStatusFailed, "PolicyUnavailable")
}

func classPolicy(class string, limit int64) *v1alpha1.QuotaPolicy {
	p := selectorPolicy(limit)
	p.Name = "class"
	p.Spec.Selector.StorageClassNames = []string{class}
	return p
}

// A label selector that cannot win for this PV does not make it unknown.
func TestPolicyUnavailable_SelectorForAnotherStorageClass(t *testing.T) {
	for class, ready := range map[string]bool{"slow": true, "fast": false} {
		t.Run(class, func(t *testing.T) {
			h := newPolicyHarness(t, maxPolicy(oneGi), classPolicy("fast", 3*oneGi))
			h.updatePV(t, func(pv *v1.PersistentVolume) { pv.Spec.StorageClassName = class })
			h.failPVCs = true
			h.sync(t)
			// Either way the new volume is held to the namespace-wide bound.
			h.want(t, oneGi, QuotaStatusApplied, "")
			if _, _, _, got := h.a.resolveFromSnapshot(h.pv(t, "pv1")); got != ready {
				t.Errorf("known = %v, want %v", got, ready)
			}
		})
	}
}

func TestPolicyUnavailable_ReapplyEntry(t *testing.T) {
	for name, tc := range map[string]struct {
		disk int64
		want int64
	}{
		"disk outranks the cache": {oneGi, oneGi},
		"limit gone from disk":    {0, 2 * oneGi},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t)
			h.sync(t)
			h.a.requireReapply(h.a.nfsPathToLocal("/exports/pv1"))
			h.state.mu.Lock()
			for id := range h.state.applied {
				if tc.disk == 0 {
					delete(h.state.applied, id)
				} else {
					h.state.applied[id] = tc.disk
				}
			}
			h.state.mu.Unlock()
			_ = h.a.ensureQuotaWith(context.Background(), h.pv(t, "pv1"), 0, &policyAttempt{unknown: true})
			if got := h.limit(t); got != tc.want {
				t.Errorf("limit = %d, want %d", got, tc.want)
			}
		})
	}
}

// The decision of a policy deleted during the outage must not stay.
func TestPolicyUnavailable_StaleDecisionClearedAfterRecovery(t *testing.T) {
	for name, between := range map[string]func(*testing.T, *policyHarness){
		"next pass": func(*testing.T, *policyHarness) {},
		"watch event first": func(t *testing.T, h *policyHarness) {
			q := newPVReconcileQueue(h.a, 1)
			defer q.queue.ShutDown()
			h.a.beginQuotaPolicyCycle(context.Background())
			h.watchEvent(t, q)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t, maxPolicy(4*oneGi))
			h.sync(t)
			h.failPolicies = true
			if err := h.dyn.Resource(quotapolicy.GroupVersionResource).Namespace("default").Delete(context.Background(), "cap", metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			h.restart(t)
			h.sync(t)
			h.failPolicies = false
			between(t, h)
			h.sync(t)
			h.want(t, 2*oneGi, QuotaStatusApplied, "")
			if got, ok := h.pv(t, "pv1").Annotations[AnnotationPolicyDecision]; ok {
				t.Errorf("stale decision %q", got)
			}
			updates := h.pvUpdates()
			h.sync(t)
			if h.pvUpdates() != updates {
				t.Errorf("rewritten more than once")
			}
		})
	}
}

// Once this process has applied for the PV, the cache is the proof: no report
// read, no apply, and equality is in enforced (KB-floored) units.
func TestPolicyUnavailable_OwnEntryIsProof(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.sync(t)
	reports, applies := countReportCalls(h.runner.callsSnapshot()), h.applyCalls()
	attempt := func(bytes int64) error {
		return h.a.ensureQuotaWith(context.Background(), h.pv(t, "pv1"), bytes, &policyAttempt{unknown: true})
	}
	if err := attempt(0); !errors.Is(err, errPolicyUnavailable) {
		t.Fatalf("err = %v", err)
	}
	if err := attempt(oneGi + 512); err != nil {
		t.Errorf("a capacity flooring to the limit: %v", err)
	}
	if countReportCalls(h.runner.callsSnapshot()) != reports || h.applyCalls() != applies {
		t.Errorf("touched the disk for a proven limit")
	}
}

// A successful listing counts as an attempt, even one missing PVC labels.
func TestPolicyUnavailable_SuccessfulListEndsDeferral(t *testing.T) {
	h := newPolicyHarness(t, selectorPolicy(oneGi))
	h.failPVCs = true
	h.a.beginQuotaPolicyCycle(context.Background())
	if !h.a.policyListAttempted() {
		t.Errorf("attempt not recorded")
	}
}

// Carrying a namespace's labels over must not drag along another namespace
// that shares its prefix.
func TestPolicyUnavailable_CarriedLabelsStayInTheirNamespace(t *testing.T) {
	a, ab := selectorPolicy(oneGi), selectorPolicy(oneGi)
	a.Namespace, ab.Namespace = "a", "a-b"
	h := newPolicyHarness(t, a, ab)
	pvcs := h.client.CoreV1().PersistentVolumeClaims("a-b")
	if _, err := pvcs.Create(context.Background(), &v1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Namespace: "a-b", Name: "x"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.a.beginQuotaPolicyCycle(context.Background())
	if err := pvcs.Delete(context.Background(), "x", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	h.client.PrependReactor("list", "persistentvolumeclaims", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if action.GetNamespace() == "a" {
			return true, nil, errors.New("denied")
		}
		return false, nil, nil
	})
	cycle := h.a.beginQuotaPolicyCycle(context.Background())
	if _, ok := cycle.pvcLabels["a-b/x"]; ok {
		t.Errorf("a-b labels carried with namespace a")
	}
}

func (h *policyHarness) attemptUnknown(t *testing.T) error {
	t.Helper()
	return h.a.ensureQuotaWith(context.Background(), h.pv(t, "pv1"), 0, &policyAttempt{unknown: true})
}

// An entry left by another PV on the path proves nothing, whatever its value.
func TestPolicyUnavailable_AnotherPVsEntryIsNotProof(t *testing.T) {
	for name, cached := range map[string]int64{"same value": 2 * oneGi, "other value": oneGi} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t)
			h.a.appliedQuotas[h.a.nfsPathToLocal("/exports/pv1")] = appliedQuota{enforcedBytes: cached, pvName: "predecessor"}
			if err := h.attemptUnknown(t); err != nil {
				t.Fatal(err)
			}
			h.want(t, 2*oneGi, QuotaStatusApplied, "")
		})
	}
}

func TestPolicyUnavailable_CachedLimitWhenDiskLostIt(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.sync(t)
	h.a.requireReapply(h.a.nfsPathToLocal("/exports/pv1"))
	h.state.mu.Lock()
	clear(h.state.applied)
	h.state.mu.Unlock()
	_ = h.attemptUnknown(t)
	h.want(t, oneGi, QuotaStatusFailed, "PolicyUnavailable")
}

// Re-applying what is in force is not a shrink, even over a directory that
// already holds more.
func TestPolicyUnavailable_ReapplyOverUsageIsNotGuarded(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.sync(t)
	h.state.setUsedBytes(3 * oneGi / 2)
	h.failPolicies = true
	h.restart(t)
	applies := h.applyCalls()
	h.sync(t)
	h.want(t, oneGi, QuotaStatusFailed, "PolicyUnavailable")
	if h.applyCalls() == applies {
		t.Errorf("the guard stopped the limit being bound again")
	}
}

// A snapshot value for a limit that is gone must not guard the new volume.
func TestPolicyUnavailable_VanishedLargerLimitDoesNotBlock(t *testing.T) {
	minimum := maxPolicy(0)
	minimum.Spec = v1alpha1.QuotaPolicySpec{MinQuota: resource.NewQuantity(3*oneGi, resource.BinarySI)}
	h := newPolicyHarness(t, minimum)
	h.sync(t)
	h.failPolicies = true
	h.restart(t)
	h.state.mu.Lock()
	clear(h.state.applied)
	h.state.mu.Unlock()
	h.sync(t)
	h.want(t, 2*oneGi, QuotaStatusApplied, "")
}

func TestPolicyUnavailable_OneWarningAcrossCauses(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.sync(t)
	h.failPolicies = true
	h.restart(t)
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	on := true
	h.failOn("report -p -b /", &on, "", errors.New("exit status 1"))
	_ = h.attemptUnknown(t)
	on = false
	_ = h.attemptUnknown(t)
	if n := strings.Count(logs.String(), "policy is unknown"); n != 1 {
		t.Errorf("warnings = %d, want 1:\n%s", n, logs.String())
	}
}

// A decision already on the PV, which this process's entry does not carry, is
// cleared once the policy is known again.
func TestPolicyUnavailable_ResyncOfAnExistingEntry(t *testing.T) {
	h := newPolicyHarness(t)
	h.updatePV(t, func(pv *v1.PersistentVolume) {
		pv.Annotations = map[string]string{AnnotationPolicyDecision: "gone/1/Unchanged/x"}
	})
	known := func(pa *policyAttempt) {
		if err := h.a.ensureQuotaWith(context.Background(), h.pv(t, "pv1"), 0, pa); err != nil {
			t.Fatal(err)
		}
	}
	known(nil)
	_ = h.attemptUnknown(t)
	known(&policyAttempt{})
	if got, ok := h.pv(t, "pv1").Annotations[AnnotationPolicyDecision]; ok {
		t.Errorf("stale decision %q", got)
	}
}

// Only policies that do not select by label count without labels, even a
// selector an unlabelled claim would satisfy.
func TestPolicyUnavailable_NegativeSelectorIsNotIndependent(t *testing.T) {
	p := selectorPolicy(oneGi)
	p.Spec.Selector.LabelSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
		{Key: "exempt", Operator: metav1.LabelSelectorOpDoesNotExist}}}
	h := newPolicyHarness(t, p)
	h.failPVCs = true
	h.sync(t)
	h.want(t, 2*oneGi, QuotaStatusApplied, "")
}

type reasonRecorder struct {
	events.Recorder
	reasons []events.Reason
}

func (r *reasonRecorder) Event(_ *v1.PersistentVolume, _ string, reason events.Reason, _ string, _ ...interface{}) {
	r.reasons = append(r.reasons, reason)
}

// On the watch path the independent policy bounds a new volume, with its
// provenance.
func TestPolicyUnavailable_WatchAppliesIndependentPolicy(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi), func() *v1alpha1.QuotaPolicy {
		p := selectorPolicy(3 * oneGi)
		p.Name = "selected"
		return p
	}())
	recorder := &reasonRecorder{Recorder: events.NewNoop()}
	h.a.SetEventRecorder(recorder)
	h.failPVCs = true
	h.a.beginQuotaPolicyCycle(context.Background())
	q := newPVReconcileQueue(h.a, 1)
	defer q.queue.ShutDown()
	h.watchEvent(t, q)
	h.want(t, oneGi, QuotaStatusApplied, "")
	if !slices.Contains(recorder.reasons, events.PolicyClamped) {
		t.Errorf("events = %v, want the clamp attributed", recorder.reasons)
	}
}

// The independent policy's StorageClass binding is still checked against the
// path, on the deferred and the sync paths.
func TestPolicyUnavailable_IndependentPolicyKeepsBindingCheck(t *testing.T) {
	bound := maxPolicy(oneGi)
	bound.Spec.Selector.StorageClassNames = []string{"fast"}
	selected := classPolicy("fast", 3*oneGi)
	for name, run := range map[string]func(*testing.T, *policyHarness){
		"sync": func(t *testing.T, h *policyHarness) { h.sync(t) },
		"deferred": func(t *testing.T, h *policyHarness) {
			h.a.beginQuotaPolicyCycle(context.Background())
			q := newPVReconcileQueue(h.a, 1)
			defer q.queue.ShutDown()
			h.watchEvent(t, q)
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t, bound, selected)
			h.updatePV(t, func(pv *v1.PersistentVolume) {
				pv.Spec.StorageClassName = "fast"
				pv.Spec.NFS.Path = "/elsewhere/pv1"
			})
			h.failPVCs = true
			run(t, h)
			h.wantStatus(t, QuotaStatusFailed, v1alpha1.ReasonStorageClassBindingPathFallbackRejected)
		})
	}
}

// A limit that does not fit int64 would turn negative; it is no answer, so
// nothing is applied from it.
func TestPolicyUnavailable_ImplausibleLiveLimitIsUnreadable(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	for _, limit := range []uint64{math.MaxInt64 + 1, math.MaxUint64} {
		snap := &passUsageSnapshot{limitsFetched: true, limits: map[string]uint64{"/x": limit}}
		if got, ok := h.a.liveLimit("/x", snap); ok {
			t.Errorf("liveLimit(%d) = %d, true; want not ok", limit, got)
		}
	}
	snap := &passUsageSnapshot{limitsFetched: true, limits: map[string]uint64{"/x": math.MaxInt64}}
	if got, ok := h.a.liveLimit("/x", snap); !ok || got != math.MaxInt64 {
		t.Errorf("liveLimit = %d, %v; want MaxInt64, true", got, ok)
	}
}

// A mapping the report cannot be attributed through says nothing about a
// limit, so it must not read as "no limit".
func TestPolicyUnavailable_UnusableMappingIsNotNoLimit(t *testing.T) {
	for name, breakMapping := range map[string]func(*testing.T, *policyHarness){
		"projects missing": func(t *testing.T, h *policyHarness) { removeFile(t, h.a.projectsFile) },
		"projid missing with its rows by name": func(t *testing.T, h *policyHarness) {
			removeFile(t, h.a.projidFile)
			h.reportByName(t)
		},
		"projects empty": func(t *testing.T, h *policyHarness) {
			if err := os.WriteFile(h.a.projectsFile, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		},
		"projects unreadable": func(t *testing.T, h *policyHarness) {
			removeFile(t, h.a.projectsFile)
			if err := os.Mkdir(h.a.projectsFile, 0o755); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t, maxPolicy(oneGi))
			h.sync(t)
			h.failPolicies = true
			h.restart(t)
			breakMapping(t, h)
			applies := h.applyCalls()
			h.sync(t)
			h.want(t, oneGi, QuotaStatusFailed, "PolicyUnavailable")
			if h.applyCalls() != applies {
				t.Errorf("applied without knowing the limit")
			}
		})
	}
}

func removeFile(t *testing.T, path string) {
	t.Helper()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
}

// reportByName prints rows the way xfs_quota does for a project it can name.
func (h *policyHarness) reportByName(t *testing.T) {
	inner := h.runner.fn
	h.runner.fn = func(name string, args ...string) ([]byte, error) {
		out, err := inner(name, args...)
		if len(args) > 2 && args[2] == "report -p -b" {
			out = []byte(strings.ReplaceAll(string(out), "#", "pv_"))
		}
		return out, err
	}
}

// A fresh node has no mapping and no limits; a used one lists the projects of
// deleted volumes. Neither may leave new volumes unlimited.
func TestPolicyUnavailable_NewVolumeWithHarmlessMappingStates(t *testing.T) {
	for name, stale := range map[string]bool{"fresh node": false, "stale ID beside a mapping": true} {
		t.Run(name, func(t *testing.T) {
			h := newPolicyHarness(t, maxPolicy(oneGi))
			if stale {
				for path, line := range map[string]string{h.a.projectsFile: "7:/elsewhere\n", h.a.projidFile: "other:7\n"} {
					if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				h.state.applied = map[string]int64{"999": oneGi}
			}
			h.failPolicies = true
			h.sync(t)
			h.wantStatus(t, QuotaStatusApplied, "")
		})
	}
}

func TestPolicyUnavailable_ReassertAuditCarriesNoPolicy(t *testing.T) {
	minimum := selectorPolicy(0)
	minimum.Name = "selected"
	minimum.Spec.MaxQuota, minimum.Spec.EnforceMax = nil, false
	minimum.Spec.MinQuota = resource.NewQuantity(3*oneGi, resource.BinarySI)
	h := newPolicyHarness(t, maxPolicy(oneGi), minimum)
	h.sync(t)
	h.failPVCs = true
	h.restart(t)
	path := filepath.Join(t.TempDir(), "audit.log")
	logger, err := audit.NewLogger(audit.Config{Enabled: true, FilePath: path})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = logger.Close() }()
	h.a.SetAuditLogger(logger)
	h.sync(t)

	h.want(t, 3*oneGi, QuotaStatusFailed, "PolicyUnavailable")
	entries := readAuditEntries(t, path)
	if len(entries) != 1 || entries[0].Policy != nil {
		t.Errorf("entries = %+v, want one without policy provenance", entries)
	}
}

// An own entry above the capacity is still a limit that differs.
func TestPolicyUnavailable_OwnLimitAboveCapacity(t *testing.T) {
	minimum := maxPolicy(0)
	minimum.Spec = v1alpha1.QuotaPolicySpec{MinQuota: resource.NewQuantity(3*oneGi, resource.BinarySI)}
	h := newPolicyHarness(t, minimum)
	h.sync(t)
	if err := h.attemptUnknown(t); !errors.Is(err, errPolicyUnavailable) {
		t.Errorf("err = %v", err)
	}
	h.want(t, 3*oneGi, QuotaStatusFailed, "PolicyUnavailable")
}

// Another PV's cached value is not this one's lost limit.
func TestPolicyUnavailable_AnotherPVsLostLimitIsNotRestored(t *testing.T) {
	h := newPolicyHarness(t)
	h.a.appliedQuotas[h.a.nfsPathToLocal("/exports/pv1")] = appliedQuota{enforcedBytes: oneGi, pvName: "predecessor", reapply: true}
	if err := h.attemptUnknown(t); err != nil {
		t.Fatal(err)
	}
	h.want(t, 2*oneGi, QuotaStatusApplied, "")
}

// The pending rewrite survives a full apply by a caller with no decision.
func TestPolicyUnavailable_ResyncSurvivesAResize(t *testing.T) {
	h := newPolicyHarness(t)
	h.updatePV(t, func(pv *v1.PersistentVolume) {
		pv.Annotations = map[string]string{AnnotationPolicyDecision: "gone/1/Unchanged/x"}
	})
	ensure := func(bytes int64, pa *policyAttempt) {
		if err := h.a.ensureQuotaWith(context.Background(), h.pv(t, "pv1"), bytes, pa); err != nil {
			t.Fatal(err)
		}
	}
	ensure(0, &policyAttempt{unknown: true})
	ensure(3*oneGi, nil)
	ensure(3*oneGi, &policyAttempt{})
	if got, ok := h.pv(t, "pv1").Annotations[AnnotationPolicyDecision]; ok {
		t.Errorf("stale decision %q", got)
	}
}

// A withheld re-application still wrote the limit, and says so.
func TestPolicyUnavailable_WithheldReassertReportsMutation(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.sync(t)
	h.restart(t)
	mutated, err := h.a.ensureQuotaMutatedWith(context.Background(), h.pv(t, "pv1"), 0, nil, &policyAttempt{unknown: true})
	if !mutated || !errors.Is(err, errPolicyUnavailable) {
		t.Errorf("mutated = %v, err = %v", mutated, err)
	}
}

// A claim named by a class-restricted policy is known without its labels.
func TestPolicyUnavailable_NamedClaimInItsStorageClass(t *testing.T) {
	named := maxPolicy(oneGi)
	named.Name = "named"
	claim := "pv1-claim"
	named.Spec.Selector.PVCName = &claim
	named.Spec.Selector.StorageClassNames = []string{"fast"}
	h := newPolicyHarness(t, named, selectorPolicy(3*oneGi))
	h.updatePV(t, func(pv *v1.PersistentVolume) { pv.Spec.StorageClassName = "fast" })
	h.failPVCs = true
	h.a.beginQuotaPolicyCycle(context.Background())
	if _, _, _, ready := h.a.resolveFromSnapshot(h.pv(t, "pv1")); !ready {
		t.Errorf("reported unknown")
	}
}

// A limit the mappings cannot place casts no doubt on a path they can.
func TestPolicyUnavailable_PlacedPathIsKnownDespiteHiddenOnes(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	snap := &passUsageSnapshot{limitsFetched: true, limitsHidden: true, limits: map[string]uint64{"/x": 5}}
	if got, ok := h.a.liveLimit("/x", snap); !ok || got != 5 {
		t.Errorf("placed path = %d, %v", got, ok)
	}
	if _, ok := h.a.liveLimit("/y", snap); ok {
		t.Errorf("unplaced path reported as known")
	}
}
