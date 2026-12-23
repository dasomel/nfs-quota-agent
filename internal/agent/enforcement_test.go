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
	"time"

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
	state  *xfsQuotaState
	rec    *warnRecorder
	oldID  string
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

	f.runner, f.state = xfsHappyRunnerWithState()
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
	if got := classifyEnforcementError(err); got != "LimitsNotEnforced" {
		t.Errorf("reason = %q", got)
	}
}

func (f *enforceFixture) heartbeat() time.Time {
	f.a.healthMu.RLock()
	defer f.a.healthMu.RUnlock()
	return f.a.lastHeartbeat
}

// onLimit runs hook before every XFS limit command.
func (f *enforceFixture) onLimit(hook func()) {
	inner := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if name == "xfs_quota" && strings.Contains(strings.Join(args, " "), "limit -p") {
			hook()
		}
		return inner(name, args...)
	}
}

func TestEnforcement_SyncHeartbeatsPerPVAndHungStepTripsLiveness(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1", "pv2", "pv3")
	f.a.SetSyncInterval(10 * time.Millisecond)
	f.a.recordSyncResult(nil) // past the startup grace

	var beats []time.Time
	hung, release := make(chan struct{}), make(chan struct{})
	f.onLimit(func() {
		beats = append(beats, f.heartbeat())
		if len(beats) == 3 {
			close(hung)
			<-release
			return
		}
		f.a.healthMu.Lock()
		f.a.lastHeartbeat = time.Unix(1, 0)
		f.a.healthMu.Unlock()
	})
	done := make(chan error, 1)
	go func() { done <- f.a.syncAllQuotas(context.Background()) }()

	<-hung
	for i, beat := range beats[1:] {
		if beat.Equal(time.Unix(1, 0)) {
			t.Errorf("no heartbeat after PV %d", i+1)
		}
	}
	time.Sleep(100 * time.Millisecond)
	if ok, _ := f.a.LivenessOK(); ok {
		t.Errorf("a hung step must fail liveness")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if time.Since(f.heartbeat()) > time.Second {
		t.Errorf("no heartbeat after the last PV")
	}
}

// standbyFixture is an HA standby on a filesystem that reports no enforcement,
// as a read-only ext4 mount does.
func standbyFixture(t *testing.T) (f *enforceFixture, activate func()) {
	t.Helper()
	f = newEnforceFixture(t, quota.FSTypeExt4, "pv1")
	marker := filepath.Join(t.TempDir(), "active")
	f.a.SetHAActiveFile(marker)
	f.set(enforceOff)
	return f, func() {
		if err := os.WriteFile(marker, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *enforceFixture) probes() int {
	n := 0
	for _, c := range f.runner.callsSnapshot() {
		if c.name == "xfs_quota" && len(c.args) > 1 && c.args[1] == "-f" {
			n++
		}
	}
	return n
}

func TestEnforcement_StandbyIsNotCheckedAndStaysReady(t *testing.T) {
	f, _ := standbyFixture(t)
	f.sync(t)
	if n := f.probes(); n != 0 {
		t.Errorf("standby ran %d enforcement checks", n)
	}
	if ok, msg := f.a.ReadinessOK(); !ok {
		t.Errorf("standby not ready: %s", msg)
	}
}

func TestEnforcement_LosingActiveDropsTheError(t *testing.T) {
	f, activate := standbyFixture(t)
	activate()
	f.sync(t)
	if ok, _ := f.a.ReadinessOK(); ok {
		t.Fatal("active and not enforced must not be ready")
	}
	if err := os.Remove(f.a.haActiveFile); err != nil {
		t.Fatal(err)
	}
	if ok, msg := f.a.ReadinessOK(); !ok {
		t.Errorf("standby before the next pass: %s", msg)
	}
	f.sync(t)
	if f.a.enforcementError() != nil {
		t.Errorf("standby still holds an enforcement error")
	}
	// Taking over again is a new outage as far as the operator is concerned.
	activate()
	f.sync(t)
	if len(f.rec.warnings) != 2 {
		t.Errorf("warnings = %v, want one per takeover", f.rec.warnings)
	}
}

func TestEnforcement_ActivationChecksBeforeAnyPV(t *testing.T) {
	t.Run("sync pass", func(t *testing.T) {
		f, activate := standbyFixture(t)
		f.sync(t)
		activate()
		f.sync(t)
		if got := f.status(t, "pv1"); got != QuotaStatusFailed || f.applyCalls() != 0 {
			t.Errorf("status = %q, applies = %d", got, f.applyCalls())
		}
	})
	t.Run("watch event", func(t *testing.T) {
		f, activate := standbyFixture(t)
		f.sync(t)
		activate()
		q := newPVReconcileQueue(f.a, 1)
		defer q.queue.ShutDown()
		q.enqueue(f.pv(t, "pv1"), 0)
		key, _ := q.queue.Get()
		q.process(context.Background(), key)
		if got := f.status(t, "pv1"); got != QuotaStatusFailed || f.applyCalls() != 0 {
			t.Errorf("status = %q, applies = %d", got, f.applyCalls())
		}
	})
	// A check made while active says nothing after a spell as standby.
	t.Run("watch event after reactivation", func(t *testing.T) {
		f, activate := standbyFixture(t)
		f.set(enforceOn)
		activate()
		f.sync(t)
		if err := os.Remove(f.a.haActiveFile); err != nil {
			t.Fatal(err)
		}
		if err := f.a.ensureQuota(context.Background(), f.pv(t, "pv1"), 0); !errors.Is(err, ErrHAStandby) {
			t.Fatalf("err = %v", err)
		}
		f.set(enforceOff)
		activate()
		if err := f.a.ensureQuota(context.Background(), f.pv(t, "pv1"), 0); !errors.Is(err, quota.ErrNotEnforced) {
			t.Errorf("err = %v, want ErrNotEnforced", err)
		}
	})
	t.Run("one check, not one per PV", func(t *testing.T) {
		for _, mode := range []string{enforceOn, enforceUnknown} {
			f, activate := standbyFixture(t)
			f.set(mode)
			activate()
			for range 3 {
				if err := f.a.ensureQuota(context.Background(), f.pv(t, "pv1"), 0); err != nil {
					t.Fatal(err)
				}
			}
			if n := f.probes(); n != 1 {
				t.Errorf("%s: checks = %d, want 1", mode, n)
			}
		}
	})
}

// The HA poller sees a standby spell no PV or pass may have seen.
func TestEnforcement_PollerStandbyInvalidatesCheck(t *testing.T) {
	f, activate := standbyFixture(t)
	f.set(enforceOn)
	activate()
	f.sync(t)

	ctx, cancel := context.WithCancel(context.Background())
	signal := make(chan struct{}, 1)
	stopped := make(chan struct{})
	go func() { f.a.runHAActivePolling(ctx, time.Millisecond, signal); close(stopped) }()
	<-signal
	if err := os.Remove(f.a.haActiveFile); err != nil {
		t.Fatal(err)
	}
	waitFor(t, time.Second, func() bool { return f.a.AppliedQuotaCount() == 0 })
	cancel()
	<-stopped

	f.set(enforceOff)
	activate()
	if err := f.a.ensureQuota(context.Background(), f.pv(t, "pv1"), 0); !errors.Is(err, quota.ErrNotEnforced) {
		t.Errorf("err = %v, want ErrNotEnforced", err)
	}
}

func TestEnforcement_OnlyOwnAppliedEntryIsDemoted(t *testing.T) {
	for name, entry := range map[string]appliedQuota{
		"seeded from projects file": {},
		"applied for another PV":    {enforcedBytes: 1 << 30, pvName: "other"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEnforceFixture(t, quota.FSTypeXFS)
			pv := newBoundPV("remote", "/exports/remote", 1)
			pv.Annotations = map[string]string{AnnotationQuotaStatus: QuotaStatusApplied}
			if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), pv, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			f.a.appliedQuotas[f.a.nfsPathToLocal("/exports/remote")] = entry
			f.sync(t)
			if got := f.status(t, "remote"); got != QuotaStatusApplied {
				t.Errorf("status = %q, want untouched", got)
			}
		})
	}
}

func TestEnforcement_AppliedCountExcludesReapply(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1", "pv2")
	f.sync(t)
	f.set(enforceOff)
	f.sync(t)
	if n := f.a.AppliedQuotaCount(); n != 0 {
		t.Errorf("applied count while not enforced = %d, want 0", n)
	}
	f.set(enforceOn)
	f.sync(t)
	if n := f.a.AppliedQuotaCount(); n != 2 {
		t.Errorf("applied count after recovery = %d, want 2", n)
	}
}

// A non-policy caller has no decision to write back, so its retry must leave
// the one already on the PV alone.
func TestEnforcement_RetryKeepsExistingDecisionAnnotation(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "pv1")
	pv := f.pv(t, "pv1")
	pv.Annotations = map[string]string{AnnotationPolicyDecision: "p/1/Clamped/abc"}
	if _, err := f.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	failNextPVUpdate(f.client)
	for range 2 {
		if err := f.a.ensureQuota(context.Background(), f.pv(t, "pv1"), 0); err != nil {
			t.Fatal(err)
		}
	}
	got := f.pv(t, "pv1").Annotations
	if got[AnnotationQuotaStatus] != QuotaStatusApplied || got[AnnotationPolicyDecision] != "p/1/Clamped/abc" {
		t.Fatalf("annotations = %v", got)
	}
}

// The state must not flip while an apply that passed its check holds mu. The
// wait can only let a missing lock slip through, never fail a correct one.
func TestEnforcement_StateFlipWaitsForInFlightApply(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.set(enforceOff)
	f.a.mu.Lock()
	done := make(chan struct{})
	go func() { f.a.refreshEnforcement(); close(done) }()
	waitFor(t, time.Second, func() bool { return f.probes() == 1 })
	time.Sleep(50 * time.Millisecond)
	if f.a.enforcementError() != nil {
		t.Errorf("state flipped while mu was held")
	}
	f.a.mu.Unlock()
	<-done
	if f.a.enforcementError() == nil {
		t.Errorf("state not published")
	}
}

// Disabled btrfs quotas are reported like any other unenforced filesystem:
// the agent keeps running and recovers, instead of exiting at startup.
func TestRun_BtrfsQuotaDisabledAtStartup(t *testing.T) {
	var mu sync.Mutex
	enabled, limit := false, ""
	f := newEnforceFixture(t, quota.FSTypeBtrfs, "pv1")
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		mu.Lock()
		defer mu.Unlock()
		switch joined := strings.Join(args, " "); {
		case name == "findmnt":
			return []byte("btrfs\n"), nil
		case strings.HasPrefix(joined, "qgroup show") && !enabled:
			return []byte("ERROR: can't list qgroups: quotas not enabled\n"), errors.New("exit status 1")
		case strings.HasPrefix(joined, "qgroup limit"):
			limit = args[2]
		case strings.HasPrefix(joined, "qgroup show -re") && limit != "":
			return []byte("0/256 16384 16384 " + limit + " none pv1\n"), nil
		}
		return nil, nil
	}
	f.a.SetSyncInterval(10 * time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- f.a.Run(ctx) }()
	defer cancel()
	waitFor(t, 5*time.Second, func() bool {
		select {
		case err := <-done:
			t.Fatalf("Run exited: %v", err)
		default:
		}
		return f.status(t, "pv1") == QuotaStatusFailed
	})
	ok, msg := f.a.ReadinessOK()
	if ok || !strings.Contains(msg, "btrfs quota enable "+f.a.quotaPath) {
		t.Errorf("readiness = %v %q, want the command that fixes it", ok, msg)
	}

	mu.Lock()
	enabled = true
	mu.Unlock()
	waitFor(t, 5*time.Second, func() bool {
		ok, _ := f.a.ReadinessOK()
		return ok && f.status(t, "pv1") == QuotaStatusApplied
	})
	cancel()
	if err := <-done; err != nil {
		t.Errorf("Run: %v", err)
	}
}

// The marker can vanish while the takeover check runs its command.
func TestEnforcement_LosingActiveDuringTakeoverWritesNothing(t *testing.T) {
	f, activate := standbyFixture(t)
	f.set(enforceOn)
	activate()
	inner := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if name == "xfs_quota" && len(args) > 1 && args[1] == "-f" {
			_ = os.Remove(f.a.haActiveFile)
		}
		return inner(name, args...)
	}

	if err := f.a.ensureQuota(context.Background(), f.pv(t, "pv1"), 0); !errors.Is(err, ErrHAStandby) {
		t.Errorf("err = %v, want ErrHAStandby", err)
	}
	if n := f.applyCalls(); n != 0 {
		t.Errorf("%d apply commands ran on a standby", n)
	}
	if n := f.pvUpdates(); n != 0 {
		t.Errorf("%d PV updates by a standby", n)
	}
}

func TestLivenessOK_FirstSyncGetsStartupGrace(t *testing.T) {
	a := newTestAgent(t, fake.NewSimpleClientset())
	a.SetSyncInterval(30 * time.Second)
	stall := func(d time.Duration) bool {
		a.healthMu.Lock()
		a.lastHeartbeat = time.Now().Add(-d)
		a.healthMu.Unlock()
		ok, _ := a.LivenessOK()
		return ok
	}

	if !stall(4 * time.Minute) {
		t.Errorf("a slow step before the first sync completes must not fail liveness yet")
	}
	if stall(6 * time.Minute) {
		t.Errorf("a hung first sync must fail liveness")
	}
	a.recordSyncResult(nil)
	if stall(4 * time.Minute) {
		t.Errorf("after the first sync the normal threshold applies")
	}
}
