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
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	typedcorev1 "k8s.io/client-go/kubernetes/typed/core/v1"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// listHook sees the context of every PV list, which the fake client drops.
type listHook struct {
	kubernetes.Interface
	hook func(context.Context) error
}

func (c listHook) CoreV1() typedcorev1.CoreV1Interface {
	return listHookCore{c.Interface.CoreV1(), c.hook}
}

type listHookCore struct {
	typedcorev1.CoreV1Interface
	hook func(context.Context) error
}

func (c listHookCore) PersistentVolumes() typedcorev1.PersistentVolumeInterface {
	return listHookPVs{c.CoreV1Interface.PersistentVolumes(), c.hook}
}

type listHookPVs struct {
	typedcorev1.PersistentVolumeInterface
	hook func(context.Context) error
}

func (p listHookPVs) List(ctx context.Context, opts metav1.ListOptions) (*v1.PersistentVolumeList, error) {
	if err := p.hook(ctx); err != nil {
		return nil, err
	}
	return p.PersistentVolumeInterface.List(ctx, opts)
}

func (f *enforceFixture) pvLists() int {
	n := 0
	for _, action := range f.client.Actions() {
		if action.Matches("list", "persistentvolumes") {
			n++
		}
	}
	return n
}

// The watch path lists only when it is about to apply.
func TestPathOverlap_WatchListsOnlyToApply(t *testing.T) {
	f, commands := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("cached", "/data/ns/pvc", 1))
	f.sync(t)
	away := f.create(t, newBoundPV("away", "/data/elsewhere", 1))
	fresh := f.create(t, newBoundPV("fresh", "/data/real/pvc", 1))

	for _, tc := range []struct {
		name  string
		pv    *v1.PersistentVolume
		lists int
		apply bool
	}{
		{"cache hit", f.pv(t, "cached"), 0, false},
		{"absent directory", away, 0, false},
		{"real apply", fresh, 1, true},
	} {
		f.client.ClearActions()
		before := commands()
		if n := processOne(t, f, tc.pv); n != 0 {
			t.Errorf("%s: requeues = %d", tc.name, n)
		}
		if got := f.pvLists(); got != tc.lists {
			t.Errorf("%s: PV lists = %d, want %d", tc.name, got, tc.lists)
		}
		if ran := commands() != before; ran != tc.apply {
			t.Errorf("%s: applied = %v, want %v", tc.name, ran, tc.apply)
		}
	}
}

// Draining the queue at shutdown still applies what was queued.
func TestPathOverlap_AppliesWhileShuttingDown(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	pv := f.create(t, newBoundPV("pv1", "/data/ns/pvc", 1))
	f.a.client = listHook{f.client, func(ctx context.Context) error { return ctx.Err() }}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rq := newPVReconcileQueue(f.a, 1)
	t.Cleanup(func() { rq.shutdown(time.Second) })
	rq.enqueue(pv, 0)
	key, _ := rq.queue.Get()
	rq.process(ctx, key)
	if f.applyCalls() == 0 {
		t.Error("the queued volume was not applied")
	}
}

func TestPathOverlap_ListIsBounded(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	pv := f.create(t, newBoundPV("pv1", "/data/ns/pvc", 1))
	lists := 0
	f.a.client = listHook{f.client, func(ctx context.Context) error {
		lists++
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > orphanRecheckTimeout {
			t.Errorf("list deadline = %v, %v; want within %v", deadline, ok, orphanRecheckTimeout)
		}
		return nil
	}}
	if err := f.a.ensureQuota(context.Background(), pv, 0); err != nil {
		t.Fatal(err)
	}
	if lists == 0 {
		t.Error("no list was made")
	}
}

// The check before the apply cannot read the other directory: no verdict, so
// no status is written and the attempt is retried.
func TestPathOverlap_UnreadableAtRecheckIsRetried(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f, commands := newGuardFixture(t, quota.FSTypeXFS, "/data")
	f.create(t, newBoundPV("child", "/data/ns/deep/late", 1))
	mine := f.create(t, newBoundPV("mine", "/data/ns", 1))
	deep := filepath.Join(f.a.nfsBasePath, "ns", "deep")
	t.Cleanup(func() { _ = os.Chmod(deep, 0o755) })
	inner := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if f.pvLists() > 0 {
			if err := os.MkdirAll(deep, 0o755); err != nil {
				t.Error(err)
			}
			if err := os.Chmod(deep, 0); err != nil {
				t.Error(err)
			}
		}
		return inner(name, args...)
	}
	err := f.a.ensureQuotaWith(context.Background(), mine, 0, &policyAttempt{unknown: true})
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("ensureQuota = %v, want a permission error", err)
	}
	if commands() != 0 || f.pvUpdates() != 0 || len(f.rec.warnings) != 0 {
		t.Errorf("commands = %d, updates = %d, warnings = %v", commands(), f.pvUpdates(), f.rec.warnings)
	}
}

// A takeover refused over an overlap is a refusal, not a failed apply.
func TestPathOverlap_TakeoverRefusalIsARefusal(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.addPV(t, "pvc-1111", "ns/data", 2)
	f.sync(t)
	f.deletePV(t, "pvc-1111")
	f.sync(t)
	f.addPV(t, "pvc-2222", "ns/data", 2)
	var logs strings.Builder
	captureDefaultLog(t, slog.NewTextHandler(&logs, nil))
	lists := 0
	f.a.client = listHook{f.client, func(context.Context) error {
		if lists++; lists == 2 {
			if err := os.MkdirAll(filepath.Join(f.a.nfsBasePath, "ns/data/sub"), 0o755); err != nil {
				t.Error(err)
			}
			if err := f.client.Tracker().Add(newBoundPV("late", "/exports/ns/data/sub", 1)); err != nil {
				t.Error(err)
			}
		}
		return nil
	}}
	err := f.a.ensureQuota(context.Background(), f.pv(t, "pvc-2222"), 0)
	if !errors.Is(err, errPathOverlap) || errors.Is(err, quota.ErrProjectConflict) {
		t.Errorf("ensureQuota = %v, want the overlap refusal alone", err)
	}
	if !strings.Contains(logs.String(), "PV path refused") {
		t.Errorf("not logged as a refusal:\n%s", logs.String())
	}
}

// The same without a verdict in a takeover: nothing is rewritten or written to
// the PV.
func TestPathOverlap_UnreadableInTakeoverIsRetried(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	f := newEnforceFixture(t, quota.FSTypeXFS)
	f.addPV(t, "pvc-1111", "ns/data", 2)
	f.sync(t)
	f.deletePV(t, "pvc-1111")
	f.sync(t)
	f.addPV(t, "pvc-2222", "ns/data", 2)
	deep := filepath.Join(f.a.nfsBasePath, "ns/data/deep")
	t.Cleanup(func() { _ = os.Chmod(deep, 0o755) })
	before, updates, lists := f.mappings(t), f.pvUpdates(), 0
	f.a.client = listHook{f.client, func(context.Context) error {
		if lists++; lists == 2 {
			if err := os.MkdirAll(filepath.Join(deep, "late"), 0o755); err != nil {
				t.Error(err)
			}
			if err := os.Chmod(deep, 0); err != nil {
				t.Error(err)
			}
			if err := f.client.Tracker().Add(newBoundPV("late", "/exports/ns/data/deep/late", 1)); err != nil {
				t.Error(err)
			}
		}
		return nil
	}}
	err := f.a.ensureQuota(context.Background(), f.pv(t, "pvc-2222"), 0)
	if !errors.Is(err, fs.ErrPermission) {
		t.Errorf("ensureQuota = %v, want a permission error", err)
	}
	if f.mappings(t) != before || f.pvUpdates() != updates {
		t.Errorf("updates %d->%d, mappings:\n%s", updates, f.pvUpdates(), f.mappings(t))
	}
}

// A directory walk can take long, so the PVs are listed again after it.
func TestPathOverlap_ListsAgainAfterAWalk(t *testing.T) {
	f, _ := newGuardFixture(t, quota.FSTypeXFS, "/data")
	pv := f.create(t, newBoundPV("pv1", "/data/ns/pvc", 1))
	writeEmptyProjectMappings(t, f.a)
	// Keep the directory under an unseen limit so the guard walks it (D54).
	underLimits(t, f.a, f.runner, pv)
	f.a.priorUsageFromDisk[filepath.Join(f.a.nfsBasePath, "ns", "pvc")] = uint64(2 * oneGi)
	f.client.ClearActions()
	if err := f.a.ensureQuota(context.Background(), pv, 0); err != nil {
		t.Fatal(err)
	}
	if got := f.pvLists(); got != 2 {
		t.Errorf("PV lists = %d, want one before the walk and one after", got)
	}
}
