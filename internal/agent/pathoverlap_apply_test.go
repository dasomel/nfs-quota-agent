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
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

func processOne(t *testing.T, f *enforceFixture, pv *v1.PersistentVolume) int {
	t.Helper()
	rq := newPVReconcileQueue(f.a, 1)
	t.Cleanup(func() { rq.shutdown(time.Second) })
	rq.enqueue(pv, 0)
	key, _ := rq.queue.Get()
	rq.process(context.Background(), key)
	return rq.rateLimiter.NumRequeues(key)
}

// Without a list nothing is applied or decided, and the watch path retries.
func TestPathOverlap_ListFailureIsRetried(t *testing.T) {
	for name, applied := range map[string]bool{"new volume": false, "resized volume": true} {
		t.Run(name, func(t *testing.T) {
			f, commands := newGuardFixture(t, quota.FSTypeXFS, "/data")
			f.create(t, newBoundPV("pv1", "/data/ns/pvc", 1))
			want := ""
			if applied {
				f.sync(t)
				want = QuotaStatusApplied
			}
			before, updates := commands(), f.pvUpdates()
			pv := f.pv(t, "pv1")
			if applied {
				pv.Spec.Capacity[v1.ResourceStorage] = resource.MustParse("2Gi")
			}
			f.client.PrependReactor("list", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("apiserver down")
			})

			if n := processOne(t, f, pv); n != 1 {
				t.Errorf("requeues = %d, want 1", n)
			}
			if commands() != before || f.pvUpdates() != updates {
				t.Errorf("commands %d->%d, updates %d->%d", before, commands(), updates, f.pvUpdates())
			}
			if got := f.status(t, "pv1"); got != want {
				t.Errorf("status = %q, want %q", got, want)
			}
		})
	}
}

// A volume of another node is skipped silently even while lists fail.
func TestPathOverlap_ListFailureSkipsMissingDirectory(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	pv := f.create(t, newBoundPV("away", "/data/elsewhere", 1))
	f.client.PrependReactor("list", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("apiserver down")
	})
	if n := processOne(t, f, pv); n != 0 {
		t.Errorf("requeues = %d, want none", n)
	}
}

func TestPathOverlap_IsNotRetried(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("child", "/data/ns/pvc", 1))
	parent := f.create(t, newBoundPV("parent", "/data/ns", 1))
	if n := processOne(t, f, parent); n != 0 {
		t.Errorf("requeues = %d, want none", n)
	}
	if total, errs, _ := f.a.ReconcileStats(); total != 1 || errs != 1 {
		t.Errorf("reconciles = %d, errors = %d, want 1 and 1", total, errs)
	}
	assertUntouched(t, f)
}

// Once per PV, and again after it was accepted or gone in between.
func TestPathOverlap_WarnedOnce(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("child", "/data/ns/pvc", 1))
	f.create(t, newBoundPV("parent", "/data/ns", 1))
	var logs strings.Builder
	captureDefaultLog(t, slog.NewTextHandler(&logs, nil))
	refusals := func(want int) {
		t.Helper()
		if n := strings.Count(logs.String(), "PV path refused"); n != want || len(f.rec.warnings) != want {
			t.Errorf("logged %d, events %d, want %d", n, len(f.rec.warnings), want)
		}
	}
	f.sync(t)
	f.sync(t)
	refusals(1)
	if strings.Contains(logs.String(), "Failed to ensure quota") {
		t.Errorf("sync logged the refusal again:\n%s", logs.String())
	}
	f.deletePV(t, "child")
	f.sync(t)
	f.create(t, newBoundPV("child", "/data/ns/pvc", 1))
	f.sync(t)
	refusals(2)
	f.deletePV(t, "parent")
	f.sync(t)
	f.create(t, newBoundPV("parent", "/data/ns", 1))
	f.sync(t)
	refusals(3)
}

// A refused guess leaves the direct volume's limit, applied again once in case
// the guess had been applied over it.
func TestPathOverlap_KeepsTheOtherVolumesEntry(t *testing.T) {
	f, commands := newGuardFixture(t, quota.FSTypeBtrfs, "/data")
	f.create(t, newBoundPV("direct", "/data/pvc-fb", 1))
	f.sync(t)
	applied := commands()
	f.create(t, newBoundPV("fb", "/elsewhere/pvc-fb", 2))
	for range 3 {
		f.sync(t)
	}
	if n := commands(); n != applied+1 {
		t.Errorf("limits set: %d -> %d, want one more", applied, n)
	}
	f.statusOf(t, "direct", QuotaStatusApplied, "")
}

// A related directory that cannot be read is no proof that it is absent.
func TestPathOverlap_UnreadableOtherDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("child", "/data/ns/pvc", 1))
	mine := f.create(t, newBoundPV("mine", "/data/ns", 1))
	dir := filepath.Join(f.a.nfsBasePath, "ns")
	if err := os.Chmod(dir, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	err := f.a.ensureQuota(context.Background(), mine, 0)
	if !errors.Is(err, fs.ErrPermission) || errors.Is(err, errPathOverlap) {
		t.Errorf("ensureQuota = %v, want a permission error", err)
	}
	assertUntouched(t, f)
}

// The child's directory shows up after the check that follows the list, while
// the live limit is read: the check before the apply sees it.
func TestPathOverlap_DirectoryAppearsBeforeApply(t *testing.T) {
	f, commands := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("child", "/data/ns/late", 1))
	mine := f.create(t, newBoundPV("mine", "/data/ns", 1))
	inner := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if f.pvLists() > 0 {
			if err := os.MkdirAll(filepath.Join(f.a.nfsBasePath, "ns", "late"), 0o755); err != nil {
				t.Error(err)
			}
		}
		return inner(name, args...)
	}
	err := f.a.ensureQuotaWith(context.Background(), mine, 0, &policyAttempt{unknown: true})
	if !errors.Is(err, errPathOverlap) {
		t.Errorf("ensureQuota = %v, want errPathOverlap", err)
	}
	if mappings := f.mappings(t); commands() != 0 || strings.Contains(mappings, ":") {
		t.Errorf("commands = %d, mappings:\n%s", commands(), mappings)
	}
	f.statusOf(t, "mine", QuotaStatusFailed, v1alpha1.ReasonPathOverlap)
}

// A takeover lists again, so a volume created in between is seen before the
// mappings are rewritten.
func TestPathOverlap_ChildAppearsDuringTakeover(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.addPV(t, "pvc-1111", "ns/data", 2)
	f.sync(t)
	f.deletePV(t, "pvc-1111")
	f.sync(t)
	f.addPV(t, "pvc-2222", "ns/data", 2)
	before, applies, lists := f.mappings(t), f.applyCalls(), 0
	f.client.PrependReactor("list", "persistentvolumes", func(k8stesting.Action) (bool, runtime.Object, error) {
		if lists++; lists == 2 {
			if err := os.MkdirAll(filepath.Join(f.a.nfsBasePath, "ns/data/sub"), 0o755); err != nil {
				t.Error(err)
			}
			if err := f.client.Tracker().Add(newBoundPV("late", "/exports/ns/data/sub", 1)); err != nil {
				t.Error(err)
			}
		}
		return false, nil, nil
	})
	err := f.a.ensureQuota(context.Background(), f.pv(t, "pvc-2222"), 0)
	if !errors.Is(err, errPathOverlap) {
		t.Errorf("ensureQuota = %v, want errPathOverlap", err)
	}
	if f.mappings(t) != before || f.applyCalls() != applies {
		t.Errorf("applies %d->%d, mappings:\n%s", applies, f.applyCalls(), f.mappings(t))
	}
	f.statusOf(t, "pvc-2222", QuotaStatusFailed, v1alpha1.ReasonPathOverlap)
}

// A volume is never judged against itself, even when the list already holds a
// newer object under its name with a path below its own.
func TestPathOverlap_NotAgainstItself(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("mine", "/data/ns/pvc", 1))
	stale := newBoundPV("mine", "/data/ns", 1)
	if err := f.a.checkPathOverlap(stale, f.a.listVolumeDirs(context.Background())); err != nil {
		t.Errorf("checkPathOverlap = %v, want nil", err)
	}
}
