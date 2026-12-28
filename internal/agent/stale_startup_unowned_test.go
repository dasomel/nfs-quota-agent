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
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// leftBehind is pv-b, 1 MiB, refused on the path of pv-a, 4 MiB with its own
// project name; pv-a is then deleted and the old mapping lines removed by
// hand, as the integration contract says to.
type leftBehind struct {
	restarted
	runner *fakeRunner
	walks  int
}

func newLeftBehind(t *testing.T, fsType string) *leftBehind {
	t.Helper()
	runner := ext4HappyRunner()
	if fsType == quota.FSTypeXFS {
		runner, _ = xfsHappyRunnerWithState()
	}
	withFakeRunner(t, runner)

	base := t.TempDir()
	pv, path := brownfieldPV(t, base, "pv-a", 4*mib, 0)
	pv.UID = "uid-a"
	pv.Annotations = map[string]string{AnnotationProjectName: "custom-a"}
	client := fake.NewSimpleClientset(pv)
	a := newTestAgentWithDirs(client, base, t.TempDir())
	a.fsType = fsType
	a.SetProcessAllNFS(true)
	writeEmptyProjectMappings(t, a)

	keptTags(t, a, runner)
	f := &leftBehind{restarted: restarted{a: a, client: client, path: path}, runner: runner}
	a.usageWalk = func(ctx context.Context, p string) (uint64, error) {
		f.walks++
		return walkUsage(ctx, p)
	}
	f.sync(t)
	f.pv = f.get(t, "pv-a")
	next := f.add(t, "pv-b")
	next.Annotations = nil
	if _, err := client.CoreV1().PersistentVolumes().Update(context.Background(), next, metav1.UpdateOptions{}); err != nil {
		t.Fatalf("update pv-b: %v", err)
	}
	f.sync(t)
	if got := f.get(t, "pv-b").Annotations[AnnotationQuotaStatus]; got != QuotaStatusFailed {
		t.Fatalf("pv-b status = %q, want failed while pv-a is there", got)
	}
	return f
}

// recover deletes pv-a, removes the mapping lines and leaves size bytes.
func (f *leftBehind) recover(t *testing.T, size int) {
	t.Helper()
	f.deleted(t, "pv-a")
	writeEmptyProjectMappings(t, f.a)
	if size > 0 {
		if err := os.WriteFile(filepath.Join(f.path, "data"), make([]byte, size), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
}

// D4 (#318): an ownerless limit over a path with no row is decided by what the
// directory measures.
func TestStaleStartupUnownedLimitIsMeasured(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4} {
		for name, tc := range map[string]struct {
			size    int
			applied bool
		}{
			"empty":               {0, true},
			"exactly the request": {mib, true},
			"more than it":        {2 * mib, false},
		} {
			t.Run(fsType+"/"+name, func(t *testing.T) {
				f := newLeftBehind(t, fsType)
				f.recover(t, tc.size)
				for range 3 {
					f.sync(t)
				}
				if tc.applied {
					f.wantApplied(t, "pv-b")
				} else {
					f.wantShrinkRefused(t, "pv-b")
				}
				if f.walks != 1 {
					t.Fatalf("walks = %d, want 1", f.walks)
				}
			})
		}
	}
}

// An unreadable report is still unknown: refused, nothing walked.
func TestStaleStartupUnownedLimitUnreadableReport(t *testing.T) {
	f := newLeftBehind(t, quota.FSTypeXFS)
	f.recover(t, 0)
	inner := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if name == "xfs_quota" && len(args) > 2 && args[2] != "" && args[2][0] == 'r' {
			return nil, errors.New("report failed")
		}
		return inner(name, args...)
	}
	f.sync(t)
	f.wantShrinkRefused(t, "pv-b")
	if f.walks != 0 {
		t.Fatalf("walks = %d, want 0", f.walks)
	}
}

// A failed walk refuses, and says which limit made the agent look.
func TestStaleStartupUnownedLimitWalkFails(t *testing.T) {
	f := newLeftBehind(t, quota.FSTypeXFS)
	f.recover(t, 0)
	f.a.usageWalk = func(context.Context, string) (uint64, error) { return 0, errors.New("walk failed") }
	err := f.a.ensureQuota(context.Background(), f.get(t, "pv-b"), 0)
	if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "last known limit is 4.0 MiB") {
		t.Fatalf("err = %v, want errUnsafeShrink naming the 4 MiB limit", err)
	}
}

// A limit this process applied for this PV is not doubted: no walk.
func TestStaleStartupOwnedLimitWithoutRowStillRefuses(t *testing.T) {
	f := newRestarted(t, 0)
	walked := false
	f.a.usageWalk = func(context.Context, string) (uint64, error) { walked = true; return 0, nil }
	writeEmptyProjectMappings(t, f.a)
	setCapacity(t, f.a, "pv-a", mib)
	f.sync(t)
	f.wantShrinkRefused(t, "pv-a")
	if walked {
		t.Fatal("walked a directory whose limit is this PV's own")
	}
}

// The start-up snapshot alone: mapping lines removed by hand, no restart since.
func TestStaleStartupLimitWithoutRowIsMeasured(t *testing.T) {
	for name, tc := range map[string]struct {
		used    uint64
		applied bool
	}{"fits": {0, true}, "holds more": {2 * mib, false}} {
		t.Run(name, func(t *testing.T) {
			f := newRestarted(t, 0)
			delete(f.a.appliedQuotas, f.path)
			f.a.usageWalk = func(context.Context, string) (uint64, error) { return tc.used, nil }
			writeEmptyProjectMappings(t, f.a)
			setCapacity(t, f.a, "pv-a", mib)
			f.sync(t)
			if tc.applied {
				f.wantApplied(t, "pv-a")
			} else {
				f.wantShrinkRefused(t, "pv-a")
			}
		})
	}
}

// The deleted PV's policy decision is not handed on to the next apply.
func TestStaleStartupSharedPathDropsTheDecision(t *testing.T) {
	f := newRestarted(t, 0)
	f.shareListed(t)
	entry := f.a.appliedQuotas[f.path]
	entry.decision = "policy-of-pv-a"
	f.a.appliedQuotas[f.path] = entry
	f.deleted(t, "pv-a")
	if err := f.a.ensureQuota(context.Background(), f.get(t, "pv-b"), 0); err != nil {
		t.Fatalf("apply pv-b: %v", err)
	}
	if got := f.a.appliedQuotas[f.path]; got.pvName != "pv-b" || got.decision != "" {
		t.Fatalf("applied = %+v, want pv-b with no decision", got)
	}
}
