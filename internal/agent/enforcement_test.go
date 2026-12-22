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
	"strings"
	"sync"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/quotapolicy"
)

const (
	enforceOn      = "on"
	enforceOff     = "off"
	enforceUnknown = "unknown"
)

// warnRecorder counts Warning events without events.Fake's dedup window, so
// a repeated emission is visible.
type warnRecorder struct {
	events.Recorder
	mu       sync.Mutex
	warnings []string
}

func (w *warnRecorder) Event(pv *v1.PersistentVolume, eventType string, _ events.Reason, _ string, _ ...interface{}) {
	if eventType == events.TypeWarning {
		w.mu.Lock()
		w.warnings = append(w.warnings, pv.Name)
		w.mu.Unlock()
	}
}

type enforceFixture struct {
	a      *QuotaAgent
	client *fake.Clientset
	runner *fakeRunner
	rec    *warnRecorder
	mu     sync.Mutex
	mode   string
}

func (f *enforceFixture) set(mode string) {
	f.mu.Lock()
	f.mode = mode
	f.mu.Unlock()
}

func newEnforceFixture(t *testing.T, fsType string, names ...string) *enforceFixture {
	t.Helper()
	f := &enforceFixture{mode: enforceOn, rec: &warnRecorder{Recorder: events.NewNoop()}}

	f.runner = xfsHappyRunner()
	if fsType == quota.FSTypeExt4 {
		f.runner = ext4HappyRunner()
	}
	inner := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if name == "xfs_quota" && len(args) > 1 && args[1] == "-f" {
			f.mu.Lock()
			defer f.mu.Unlock()
			switch f.mode {
			case enforceOn:
				return []byte(xfsStateOutput("ON")), nil
			case enforceOff:
				return []byte(xfsStateOutput("OFF")), nil
			}
			return nil, errors.New("xfs_quota: executable file not found")
		}
		return inner(name, args...)
	}
	withFakeRunner(t, f.runner)

	f.client = fake.NewSimpleClientset()
	f.a = newTestAgent(t, f.client)
	f.a.fsType = fsType
	f.a.SetProcessAllNFS(true)
	f.a.SetEventRecorder(f.rec)
	f.a.recordHeartbeat()
	f.a.setFilesystemDetected(true)
	f.a.setQuotaAvailable(true)
	for _, name := range names {
		if err := os.MkdirAll(filepath.Join(f.a.nfsBasePath, name), 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		pv := newBoundPV(name, "/exports/"+name, 2)
		if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), pv, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create PV: %v", err)
		}
	}
	return f
}

func (f *enforceFixture) sync(t *testing.T) {
	t.Helper()
	err := f.a.syncAllQuotas(context.Background())
	f.a.recordSyncResult(err)
	if err != nil {
		t.Fatalf("syncAllQuotas: %v", err)
	}
}

func (f *enforceFixture) pv(t *testing.T, name string) *v1.PersistentVolume {
	t.Helper()
	pv, err := f.client.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get PV: %v", err)
	}
	return pv
}

func (f *enforceFixture) status(t *testing.T, name string) string {
	t.Helper()
	return f.pv(t, name).Annotations[AnnotationQuotaStatus]
}

// applyCalls counts the commands that mutate quota state.
func (f *enforceFixture) applyCalls() int {
	n := 0
	for _, c := range f.runner.callsSnapshot() {
		joined := strings.Join(c.args, " ")
		if c.name == "setquota" && c.args[0] != "-V" || c.name == "chattr" ||
			c.name == "xfs_quota" && (strings.Contains(joined, "limit -p") || strings.Contains(joined, "project -s")) {
			n++
		}
	}
	return n
}

func (f *enforceFixture) pvUpdates() int {
	n := 0
	for _, action := range f.client.Actions() {
		if action.GetVerb() == "update" && action.GetResource().Resource == "persistentvolumes" {
			n++
		}
	}
	return n
}

func TestEnforcement_OffAtStartupThenOn(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		t.Run(fsType, func(t *testing.T) {
			f := newEnforceFixture(t, fsType, "pv1")
			f.set(enforceOff)
			f.sync(t)

			if got := f.status(t, "pv1"); got != QuotaStatusFailed {
				t.Errorf("status = %q, want failed", got)
			}
			if n := f.applyCalls(); n != 0 {
				t.Errorf("%d apply commands ran while not enforced", n)
			}
			ok, msg := f.a.ReadinessOK()
			if ok || !strings.Contains(msg, "not enforced") || !strings.Contains(msg, f.a.quotaPath) || !strings.Contains(msg, "Enforcement: OFF") {
				t.Errorf("readiness = %v %q, want not ready naming path and cause", ok, msg)
			}
			if ok, msg := f.a.LivenessOK(); !ok {
				t.Errorf("liveness affected: %s", msg)
			}

			f.set(enforceOn)
			f.sync(t)
			if got := f.status(t, "pv1"); got != QuotaStatusApplied {
				t.Errorf("status after recovery = %q, want applied", got)
			}
			if ok, msg := f.a.ReadinessOK(); !ok {
				t.Errorf("readiness after recovery: %s", msg)
			}
		})
	}
}

func TestEnforcement_OffAtRuntimeThenBack(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		t.Run(fsType, func(t *testing.T) {
			f := newEnforceFixture(t, fsType, "pv1", "pv2")
			f.sync(t)
			applied := f.applyCalls()

			f.set(enforceOff)
			f.sync(t)
			for _, name := range []string{"pv1", "pv2"} {
				if got := f.status(t, name); got != QuotaStatusFailed {
					t.Errorf("%s status = %q, want failed", name, got)
				}
			}
			err := f.a.ensureQuota(context.Background(), f.pv(t, "pv1"), 0)
			if !errors.Is(err, quota.ErrNotEnforced) {
				t.Errorf("cached path err = %v, want ErrNotEnforced", err)
			}

			updates := f.pvUpdates()
			f.sync(t)
			f.sync(t)
			if got := f.pvUpdates(); got != updates {
				t.Errorf("status rewritten on every pass: %d -> %d", updates, got)
			}
			if len(f.rec.warnings) != 2 {
				t.Errorf("warnings = %v, want one per PV", f.rec.warnings)
			}
			if f.applyCalls() != applied {
				t.Errorf("apply commands ran while not enforced")
			}

			// Recovery re-applies: btrfs drops limits when quotas are
			// disabled, so a status rewrite alone could claim a limit that is gone.
			f.set(enforceOn)
			f.sync(t)
			if got := f.status(t, "pv1"); got != QuotaStatusApplied {
				t.Errorf("status = %q, want applied", got)
			}
			if got := f.applyCalls(); got != 2*applied {
				t.Errorf("apply calls = %d, want %d", got, 2*applied)
			}

			f.set(enforceOff)
			f.sync(t)
			if len(f.rec.warnings) != 4 {
				t.Errorf("warnings = %v, want a new one per PV on the next transition", f.rec.warnings)
			}
		})
	}
}

// An outage is reported once, not as an error per PV on every pass, and a PV
// re-created under the same name is warned about again.
func TestEnforcement_OutageIsNotReportedPerPass(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	f.set(enforceOff)
	f.sync(t)
	f.sync(t)
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Errorf("error logged per pass:\n%s", logs.String())
	}

	pvs := f.client.CoreV1().PersistentVolumes()
	if err := pvs.Delete(context.Background(), "pv1", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	if _, err := pvs.Create(context.Background(), newBoundPV("pv1", "/exports/pv1", 2), metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	if len(f.rec.warnings) != 2 {
		t.Errorf("warnings = %v, want one for each incarnation", f.rec.warnings)
	}
}

func TestEnforcement_UnknownKeepsPreviousState(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeExt4, "pv1")
	f.set(enforceUnknown)
	f.sync(t)
	if got := f.status(t, "pv1"); got != QuotaStatusApplied {
		t.Fatalf("unknown at startup: status = %q, want applied", got)
	}
	if ok, msg := f.a.ReadinessOK(); !ok {
		t.Fatalf("unknown at startup: not ready: %s", msg)
	}

	f.set(enforceOff)
	f.sync(t)
	f.set(enforceUnknown)
	f.sync(t)
	if got := f.status(t, "pv1"); got != QuotaStatusFailed {
		t.Errorf("unknown after off: status = %q, want failed", got)
	}
	if ok, _ := f.a.ReadinessOK(); ok {
		t.Errorf("unknown after off: became ready")
	}
}

func TestEnforcement_StandbyWritesNothing(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
	f.a.SetHAActiveFile(filepath.Join(t.TempDir(), "absent"))
	f.set(enforceOff)
	f.client.ClearActions()
	f.sync(t)
	if f.pvUpdates() != 0 || f.applyCalls() != 0 || len(f.rec.warnings) != 0 {
		t.Errorf("standby wrote: updates=%d applies=%d warnings=%v", f.pvUpdates(), f.applyCalls(), f.rec.warnings)
	}
}

func TestEnforcement_ShrinkGuardSurvivesOutage(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	runner, state := xfsHappyRunnerWithState()
	inner := runner.fn
	runner.fn = func(name string, args ...string) ([]byte, error) {
		if name == "xfs_quota" && len(args) > 1 && args[1] == "-f" {
			f.mu.Lock()
			defer f.mu.Unlock()
			return []byte(xfsStateOutput(map[string]string{enforceOn: "ON", enforceOff: "OFF"}[f.mode])), nil
		}
		return inner(name, args...)
	}
	withFakeRunner(t, runner)
	if err := os.MkdirAll(filepath.Join(f.a.nfsBasePath, "pv1"), 0o755); err != nil {
		t.Fatal(err)
	}
	pv := newBoundPV("pv1", "/exports/pv1", 2)
	if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), pv, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	f.set(enforceOff)
	f.sync(t)

	state.setUsedBytes(1536 << 20)
	current := f.pv(t, "pv1")
	current.Spec.Capacity = v1.ResourceList{v1.ResourceStorage: *resource.NewQuantity(1<<30, resource.BinarySI)}
	if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), current, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.set(enforceOn)
	f.a.refreshEnforcement()
	err := f.a.ensureQuota(context.Background(), f.pv(t, "pv1"), 0)
	if !errors.Is(err, errUnsafeShrink) {
		t.Fatalf("err = %v, want errUnsafeShrink", err)
	}
}

// failNextPVUpdate fails exactly one PV update.
func failNextPVUpdate(client *fake.Clientset) {
	failed := false
	client.PrependReactor("update", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
		if failed {
			return false, nil, nil
		}
		failed = true
		return true, nil, errors.New("simulated conflict")
	})
}

func TestEnforcement_FailedStatusWriteIsRetried(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
	failNextPVUpdate(f.client)
	f.sync(t)
	if got := f.status(t, "pv1"); got != "" {
		t.Fatalf("precondition: status = %q", got)
	}
	applied := f.applyCalls()

	f.sync(t)
	if got := f.status(t, "pv1"); got != QuotaStatusApplied {
		t.Fatalf("status = %q, want applied", got)
	}
	if f.applyCalls() != applied {
		t.Errorf("retry re-applied the quota")
	}
	updates := f.pvUpdates()
	f.sync(t)
	if f.pvUpdates() != updates {
		t.Errorf("status written again after it succeeded")
	}
}

func TestEnforcement_FailedStatusWriteRetryKeepsDecision(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
	pa := &policyAttempt{winner: &v1alpha1.QuotaPolicy{ObjectMeta: metav1.ObjectMeta{Name: "p", Generation: 1}},
		decision: quotapolicy.BoundDecision{Outcome: quotapolicy.BoundClampedToMax}}
	failNextPVUpdate(f.client)
	if err := f.a.ensureQuotaWith(context.Background(), f.pv(t, "pv1"), 1<<30, pa); err != nil {
		t.Fatal(err)
	}
	if err := f.a.ensureQuota(context.Background(), f.pv(t, "pv1"), 1<<30); err != nil {
		t.Fatal(err)
	}
	got := f.pv(t, "pv1").Annotations
	if got[AnnotationQuotaStatus] != QuotaStatusApplied || !strings.HasPrefix(got[AnnotationPolicyDecision], "p/1/") {
		t.Fatalf("annotations = %v", got)
	}
}

func TestEnforcement_DirectoryDisappearsAndReturns(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
	f.sync(t)
	applied := f.applyCalls()
	dir := filepath.Join(f.a.nfsBasePath, "pv1")

	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := f.a.ensureQuota(context.Background(), f.pv(t, "pv1"), 0); err != nil {
		t.Fatalf("missing directory must stay a nil error: %v", err)
	}
	if got := f.status(t, "pv1"); got != QuotaStatusFailed {
		t.Fatalf("status = %q, want failed", got)
	}
	updates := f.pvUpdates()
	f.sync(t)
	if f.pvUpdates() != updates {
		t.Errorf("status rewritten while still missing")
	}

	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f.sync(t)
	if got := f.status(t, "pv1"); got != QuotaStatusApplied {
		t.Errorf("status = %q, want applied", got)
	}
	if got := f.applyCalls(); got != 2*applied {
		t.Errorf("apply calls = %d, want %d", got, 2*applied)
	}
}

// Another node's PV is missing here too; its applied status belongs to that node.
func TestEnforcement_OtherNodesPVIsLeftAlone(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	pv := newBoundPV("remote", "/exports/remote", 1)
	pv.Annotations = map[string]string{AnnotationQuotaStatus: QuotaStatusApplied}
	if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), pv, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.set(enforceOff)
	f.sync(t)
	if got := f.status(t, "remote"); got != QuotaStatusApplied {
		t.Errorf("status = %q, want untouched", got)
	}
}

func TestEnforcement_QueueDoesNotRetry(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
	f.set(enforceOff)
	f.a.refreshEnforcement()
	q := newPVReconcileQueue(f.a, 1)
	defer q.queue.ShutDown()
	q.enqueue(f.pv(t, "pv1"), 0)
	key, _ := q.queue.Get()
	q.process(context.Background(), key)

	if n := f.a.ReconcileRetryStats()[retryReasonApplyError]; n != 0 {
		t.Errorf("retries = %d, want 0", n)
	}
	if _, errs, _ := f.a.ReconcileStats(); errs != 1 {
		t.Errorf("reconcile errors = %d, want 1", errs)
	}
}

func TestEnforcement_PolicyReason(t *testing.T) {
	err := errors.Join(errors.New("pv1"), quota.ErrNotEnforced)
	if got := classifyEnforcementError(err); got != v1alpha1.ReasonFilesystemUnavailable {
		t.Errorf("reason = %q", got)
	}
}
