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
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/status"
)

func (f *enforceFixture) createPV(t *testing.T, pv *v1.PersistentVolume) {
	t.Helper()
	if _, err := f.client.CoreV1().PersistentVolumes().Create(context.Background(), pv, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create PV: %v", err)
	}
}

func (f *enforceFixture) wantCounts(t *testing.T, pending, applied int, failed map[string]int) {
	t.Helper()
	got := f.a.PVStatusCounts()
	if got.Pending != pending || got.Applied != applied || len(got.Failed) != len(failed) ||
		(len(failed) > 0 && !reflect.DeepEqual(got.Failed, failed)) {
		t.Errorf("counts = %+v, want pending %d applied %d failed %v", got, pending, applied, failed)
	}
}

func TestPVStatusCounts_SyncReplacesSnapshot(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "good", "broken")
	f.wantCounts(t, 0, 0, nil) // nothing before the first sync

	// The export root is refused (UnsafePath); no directory and not Bound are skipped.
	f.createPV(t, newBoundPV("root", "/exports", 2))
	f.createPV(t, newBoundPV("elsewhere", "/exports/elsewhere", 2))
	released := newBoundPV("released", "/exports/released", 2)
	released.Status.Phase = v1.VolumeReleased
	f.createPV(t, released)
	broken := true
	f.failOn("broken", &broken, "boom", errors.New("exit status 1"))

	want := map[string]int{v1alpha1.ReasonEnforcementFailed: 1, v1alpha1.ReasonUnsafePath: 1}
	for range 2 { // the second pass must not accumulate
		f.sync(t)
		f.wantCounts(t, 0, 1, want)
	}

	f.deletePV(t, "root")
	f.deletePV(t, "broken")
	f.sync(t)
	f.wantCounts(t, 0, 1, nil)
}

func TestPVStatusCounts_ListFailureKeepsLastCompletedSync(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "good")
	f.sync(t)
	f.client.PrependReactor("list", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("api down")
	})
	if err := f.a.syncAllQuotas(context.Background()); err == nil {
		t.Fatal("sync succeeded without a PV list")
	}
	f.wantCounts(t, 0, 1, nil)
}

func TestPVStatusCounts_SyncCutShortByShutdownIsNotPublished(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "good")
	f.sync(t)
	f.addPV(t, "late", "late", 2)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := f.a.syncAllQuotas(ctx); err != nil {
		t.Fatal(err)
	}
	f.wantCounts(t, 0, 1, nil)
}

// A directory that vanishes under a volume this process limited is demoted to
// failed by the agent, so it is counted; one it never limited is not.
func TestPVStatusCounts_OwnDirectoryGone(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "good")
	f.sync(t)
	if err := os.RemoveAll(filepath.Join(f.a.nfsBasePath, "good")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		f.sync(t)
		f.wantCounts(t, 0, 0, map[string]int{v1alpha1.ReasonFilesystemUnavailable: 1})
	}
}

func TestPVStatusCounts_NotEnforcedAndStandby(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "good")
	f.set(enforceOff)
	f.sync(t)
	f.wantCounts(t, 0, 0, map[string]int{v1alpha1.ReasonLimitsNotEnforced: 1})

	f.a.SetHAActiveFile(filepath.Join(t.TempDir(), "active")) // absent: standby
	f.sync(t)
	f.wantCounts(t, 0, 0, nil)
}

// The reasons the gauge can carry are the Reason* constants below, whatever
// the error, which bounds its series.
func TestAddSyncOutcome(t *testing.T) {
	reasons := []string{
		v1alpha1.ReasonEnforcementFailed,
		v1alpha1.ReasonFilesystemUnavailable,
		v1alpha1.ReasonProjectIDExhausted,
		v1alpha1.ReasonHAStandby,
		v1alpha1.ReasonUnsafeShrinkRejected,
		v1alpha1.ReasonStorageClassBindingPathFallbackRejected,
		v1alpha1.ReasonLimitsNotEnforced,
		v1alpha1.ReasonPolicyUnavailable,
		v1alpha1.ReasonUnsafePath,
		v1alpha1.ReasonPathOverlap,
	}
	for _, err := range []error{
		errProjectIDExhausted, errLocalDirectoryMissing, quota.ErrNotEnforced, errPolicyUnavailable,
		errUnsafePath, errPathOverlap, errUnsafeShrink, errStorageClassBindingPathFallback,
		errQuotaVerificationFailed, errors.New("/exports/tenant: 3 GiB used"),
	} {
		var c status.PVStatusCounts
		addSyncOutcome(&c, fmt.Errorf("PV x: %w", err), false, "")
		for reason, n := range c.Failed {
			if n != 1 || !slices.Contains(reasons, reason) {
				t.Errorf("%v counted as %q x%d", err, reason, n)
			}
		}
		if len(c.Failed) != 1 || c.Applied+c.Pending != 0 {
			t.Errorf("%v: counts = %+v", err, c)
		}
	}

	notMeasured := fmt.Errorf("%w: %w", errUnsafeShrink, errNotMeasuredYet)
	for _, tc := range []struct {
		name      string
		err       error
		annotated string
		pending   int
		failed    int
	}{
		{"not measured, new volume", notMeasured, "", 1, 0},
		{"not measured, said applied", notMeasured, QuotaStatusApplied, 0, 1},
		{"not measured, said failed", notMeasured, QuotaStatusFailed, 0, 1},
		{"overlap unknown", fmt.Errorf("%w: unreadable", errOverlapUnknown), QuotaStatusApplied, 1, 0},
		{"standby", ErrHAStandby, QuotaStatusApplied, 0, 0},
	} {
		var c status.PVStatusCounts
		addSyncOutcome(&c, tc.err, false, tc.annotated)
		failed := c.Failed[v1alpha1.ReasonUnsafeShrinkRejected]
		if c.Pending != tc.pending || failed != tc.failed || len(c.Failed) != tc.failed || c.Applied != 0 {
			t.Errorf("%s: counts = %+v", tc.name, c)
		}
	}
}

func TestLimitsEnforcement(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS, "good")
	want := func(step string, enforced, checked bool) {
		t.Helper()
		if e, c := f.a.LimitsEnforcement(); e != enforced || c != checked {
			t.Errorf("%s: enforced, checked = %v, %v, want %v, %v", step, e, c, enforced, checked)
		}
	}
	want("before the first check", false, false)
	f.set(enforceUnknown)
	f.sync(t)
	want("never answered", false, false)
	f.set(enforceOn)
	f.sync(t)
	want("on", true, true)
	f.set(enforceUnknown)
	f.sync(t)
	want("latest check undecided after on", false, false)
	f.set(enforceOn)
	f.sync(t)
	want("answers again", true, true)
	f.set(enforceOff)
	f.sync(t)
	want("off", false, true)
	f.set(enforceUnknown)
	f.sync(t)
	want("latest check undecided after off", false, false)
	// Only the gauges forget: applies and readiness keep the last answer.
	if f.a.enforcementError() == nil {
		t.Error("undecided check dropped the enforcement error")
	}
	f.set(enforceOff)
	f.sync(t)
	want("off again", false, true)
	f.a.SetHAActiveFile(filepath.Join(t.TempDir(), "active"))
	want("standby before its next sync", false, false)
	f.sync(t)
	f.a.SetHAActiveFile("")
	want("taken over, not asked yet", false, false)
}
