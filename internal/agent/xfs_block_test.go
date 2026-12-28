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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/quotapolicy"
)

// #374, measured on XFS with 4 KiB blocks: 2000000 is sent as bhard=1953k
// (1999872) and held as 489 blocks = 2002944.
const (
	decimalSize     = 2_000_000
	decimalHeld     = 2_002_944
	alignedSize     = 2_097_152 // 2Mi
	decimalVolume   = "pv-dec"
	decimalNFSPath  = "/exports/pvc-dec"
	decimalLimitCmd = "limit -p bhard=1953k "
)

// changingCommands is the xfs_quota commands since from that change the
// filesystem, without their project ID and path.
func changingCommands(runner *fakeRunner, from int) []string {
	var cmds []string
	for _, c := range runner.callsSnapshot()[from:] {
		if len(c.args) >= 3 {
			for _, verb := range []string{"limit -p", "project -s"} {
				if strings.HasPrefix(c.args[2], verb) {
					cmds = append(cmds, verb)
				}
			}
		}
	}
	return cmds
}

func sizedVolume(t *testing.T, size int64) (*QuotaAgent, *v1.PersistentVolume, *fake.Clientset) {
	t.Helper()
	pv := &v1.PersistentVolume{
		ObjectMeta: metav1.ObjectMeta{Name: decimalVolume},
		Spec: v1.PersistentVolumeSpec{
			Capacity: v1.ResourceList{v1.ResourceStorage: *resource.NewQuantity(size, resource.DecimalSI)},
			PersistentVolumeSource: v1.PersistentVolumeSource{
				NFS: &v1.NFSVolumeSource{Server: "nfs.example.com", Path: decimalNFSPath},
			},
			ClaimRef: &v1.ObjectReference{Namespace: "default", Name: "claim"},
		},
		Status: v1.PersistentVolumeStatus{Phase: v1.VolumeBound},
	}
	client := fake.NewSimpleClientset(pv)
	a := newTestAgent(t, client)
	a.fsType = quota.FSTypeXFS
	a.processAllNFS = true
	if err := os.MkdirAll(a.nfsPathToLocal(decimalNFSPath), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	writeEmptyProjectMappings(t, a)
	return a, pv, client
}

func syncVolume(t *testing.T, a *QuotaAgent) *v1.PersistentVolume {
	t.Helper()
	if err := a.syncAllQuotas(context.Background()); err != nil {
		t.Fatalf("syncAllQuotas: %v", err)
	}
	pv, err := a.client.CoreV1().PersistentVolumes().Get(context.Background(), decimalVolume, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	return pv
}

// restartedXFS is a new process on the same export, API server and filesystem.
func restartedXFS(a *QuotaAgent) *QuotaAgent {
	next := newTestAgentWithDirs(a.client.(*fake.Clientset), a.nfsBasePath, a.stateDir)
	next.fsType = quota.FSTypeXFS
	next.processAllNFS = true
	next.primeAppliedQuotasFromDiskOnce()
	return next
}

func TestXFSDecimalSizeBecomesAppliedAndStaysQuiet(t *testing.T) {
	runner := xfsHappyRunner()
	withFakeRunner(t, runner)
	a, _, _ := sizedVolume(t, decimalSize)

	pv := syncVolume(t, a)
	if got := pv.Annotations[AnnotationQuotaStatus]; got != QuotaStatusApplied {
		t.Fatalf("status = %q, want applied", got)
	}
	if got := pv.Annotations[AnnotationEnforcedLimitBytes]; got != strconv.Itoa(decimalHeld) {
		t.Errorf("enforced-limit-bytes = %q, want %d", got, decimalHeld)
	}
	// The command is the one every earlier version ran.
	if !slices.ContainsFunc(runner.callsSnapshot(), func(c fakeCall) bool {
		return len(c.args) >= 3 && strings.HasPrefix(c.args[2], decimalLimitCmd)
	}) {
		t.Errorf("no %q command", decimalLimitCmd)
	}

	from := len(runner.callsSnapshot())
	syncVolume(t, a)
	if cmds := changingCommands(runner, from); len(cmds) != 0 {
		t.Errorf("second sync ran %v, want nothing", cmds)
	}
	if got := a.VerificationFailures(); got != 0 {
		t.Errorf("verification failures = %d, want 0", got)
	}
}

// A volume filled between the KiB sent and the limit XFS holds is within its
// limit: a restart must treat it like an aligned one, not as a shrink below
// usage.
func TestXFSDecimalSizeRestartLikeAligned(t *testing.T) {
	restart := func(t *testing.T, size, used int64) []string {
		runner, state := xfsHappyRunnerWithState()
		withFakeRunner(t, runner)
		a, _, _ := sizedVolume(t, size)
		syncVolume(t, a)
		state.setUsedBytes(used)

		next := restartedXFS(a)
		rec := events.NewFake(30 * time.Second)
		next.SetEventRecorder(rec)
		from := len(runner.callsSnapshot())
		pv := syncVolume(t, next)
		if got := pv.Annotations[AnnotationQuotaStatus]; got != QuotaStatusApplied {
			t.Errorf("size %d: status after restart = %q, want applied", size, got)
		}
		if got := next.UsageAboveLimit(); got != 0 {
			t.Errorf("size %d: usage above limit = %d, want 0", size, got)
		}
		cmds := changingCommands(runner, from)
		second := len(runner.callsSnapshot())
		syncVolume(t, next)
		if again := changingCommands(runner, second); len(again) != 0 {
			t.Errorf("size %d: second sync after restart ran %v", size, again)
		}
		return cmds
	}
	aligned := restart(t, alignedSize, alignedSize)
	decimal := restart(t, decimalSize, decimalHeld)
	if !slices.Equal(decimal, aligned) {
		t.Errorf("restart ran %v for a decimal size, %v for an aligned one", decimal, aligned)
	}
}

// Only the kernel's rounding is accepted: one block off either way fails.
func TestXFSDecimalSizeOneBlockOffFails(t *testing.T) {
	for _, off := range []int64{-testBlockSize, testBlockSize} {
		state := &xfsQuotaState{}
		runner := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			if name == "xfs_quota" && len(args) >= 3 && args[1] == "-c" {
				if out, ok := state.handle(args[2]); ok {
					state.mu.Lock()
					defer state.mu.Unlock()
					if strings.HasPrefix(args[2], "limit -p") {
						for id := range state.applied {
							state.applied[id] = decimalHeld + off
						}
					}
					return out, nil
				}
			}
			return []byte(xfsStateOutput("ON")), nil
		}}
		withFakeRunner(t, runner)
		a, _, _ := sizedVolume(t, decimalSize)

		pv := syncVolume(t, a)
		if got := pv.Annotations[AnnotationQuotaStatus]; got != QuotaStatusFailed {
			t.Errorf("off by %d: status = %q, want failed", off, got)
		}
		if got := a.VerificationFailures(); got != 1 {
			t.Errorf("off by %d: verification failures = %d, want 1", off, got)
		}
	}
}

// Under an unknown policy the live limit of a decimal size is the wanted one.
func TestXFSDecimalSizeUnderUnknownPolicy(t *testing.T) {
	runner := xfsHappyRunner()
	withFakeRunner(t, runner)
	a, pv, _ := sizedVolume(t, decimalSize)
	syncVolume(t, a)

	next := restartedXFS(a)
	if err := next.ensureQuotaWith(context.Background(), pv, 0, &policyAttempt{unknown: true}); err != nil {
		t.Fatalf("ensureQuota: %v", err)
	}
	updated, err := next.client.CoreV1().PersistentVolumes().Get(context.Background(), pv.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	if got := updated.Annotations[AnnotationQuotaStatus]; got != QuotaStatusApplied {
		t.Errorf("status = %q (%s), want applied", got, updated.Annotations[AnnotationQuotaStatusReason])
	}
}

// failingBlockSize makes statfs fail once ok reads have been served.
func failingBlockSize(t *testing.T, ok int) (restore func()) {
	t.Helper()
	restore = quota.SetBlockSizeReaderForTesting(func(string) (int64, error) {
		if ok > 0 {
			ok--
			return testBlockSize, nil
		}
		return 0, errors.New("statfs: input/output error")
	})
	t.Cleanup(restore)
	return restore
}

func TestXFSBlockSizeUnreadableLeavesVolumeAlone(t *testing.T) {
	runner := xfsHappyRunner()
	withFakeRunner(t, runner)
	a, _, client := sizedVolume(t, alignedSize)
	syncVolume(t, a)

	restore := failingBlockSize(t, 0)
	for name, agent := range map[string]*QuotaAgent{"running": a, "restarted": restartedXFS(a)} {
		from := len(runner.callsSnapshot())
		writes := len(client.Actions())
		pv := syncVolume(t, agent)
		if cmds := changingCommands(runner, from); len(cmds) != 0 {
			t.Errorf("%s: ran %v without a block size", name, cmds)
		}
		for _, action := range client.Actions()[writes:] {
			if action.GetVerb() == "update" {
				t.Errorf("%s: wrote the PV without a block size", name)
			}
		}
		if got := pv.Annotations[AnnotationQuotaStatus]; got != QuotaStatusApplied {
			t.Errorf("%s: status = %q, want applied", name, got)
		}
		if got := agent.PVStatusCounts(); got.Pending != 1 || len(got.Failed) != 0 {
			t.Errorf("%s: counts = %+v, want one pending", name, got)
		}
	}

	restore()
	syncVolume(t, a)
	if got := a.PVStatusCounts(); got.Applied != 1 {
		t.Errorf("counts once the block size is back = %+v, want one applied", got)
	}
}

// The other backends never ask for a block size.
func TestExt4NeedsNoBlockSize(t *testing.T) {
	withFakeRunner(t, ext4HappyRunner())
	a, _, _ := sizedVolume(t, decimalSize)
	a.fsType = quota.FSTypeExt4
	failingBlockSize(t, 0)

	pv := syncVolume(t, a)
	if got := pv.Annotations[AnnotationQuotaStatus]; got != QuotaStatusApplied {
		t.Fatalf("status = %q, want applied", got)
	}
	if got := pv.Annotations[AnnotationEnforcedLimitBytes]; got != "1999872" {
		t.Errorf("enforced-limit-bytes = %q, want 1999872", got)
	}
}

// The drift check compares a decimal size like the read-back does, and says
// "unknown", not "drifted", when it cannot read the block size.
func TestXFSDecimalSizeDriftCheck(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reads int // block size reads the second sync may make
		want  string
	}{
		{"readable", 10, "False"},
		{"unreadable for the check", 1, "Unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			withFakeRunner(t, xfsHappyRunner())
			a, pv := quotaPolicyTestFixture(t)
			a.SetQuotaPolicyEnabled(true)
			a.SetQuotaPolicySingleWriter(true)
			p := gi1MaxPolicy("default", "cap-at-1gi")
			dyn := newFakeQuotaPolicyClient(t, p)
			a.SetDynamicClient(dyn)
			rec := events.NewFake(30 * time.Second)
			a.SetEventRecorder(rec)
			pv.Spec.Capacity[v1.ResourceStorage] = *resource.NewQuantity(decimalSize, resource.DecimalSI)
			if _, err := a.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
				t.Fatalf("update pv: %v", err)
			}
			if err := a.syncAllQuotas(context.Background()); err != nil {
				t.Fatalf("syncAllQuotas: %v", err)
			}

			failingBlockSize(t, tc.reads)
			if err := a.syncAllQuotas(context.Background()); err != nil {
				t.Fatalf("syncAllQuotas: %v", err)
			}
			got, err := dyn.Resource(quotapolicy.GroupVersionResource).Namespace(p.Namespace).Get(context.Background(), p.Name, metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get policy: %v", err)
			}
			assertConditionStatus(t, got, "Drifted", tc.want)
			if n := rec.Count(pv.Name, events.QuotaDrifted); n != 0 {
				t.Errorf("QuotaDrifted events = %d, want 0", n)
			}
		})
	}
}

// The block size decides what is compared, not whether a volume is judged: the
// verdicts that need no size stand also when statfs fails.
func TestXFSBlockSizeUnreadableKeepsOtherVerdicts(t *testing.T) {
	// statfsOfExport fails as statfs does once the export is gone.
	statfsOfExport := func(path string) (int64, error) {
		if _, err := os.Stat(path); err != nil {
			return 0, err
		}
		return testBlockSize, nil
	}

	t.Run("export gone", func(t *testing.T) {
		f := newEnforceFixture(t, quota.FSTypeXFS, "data")
		t.Cleanup(quota.SetBlockSizeReaderForTesting(statfsOfExport))
		f.sync(t)
		f.statusOf(t, "data", QuotaStatusApplied, "")
		if err := os.RemoveAll(f.a.nfsBasePath); err != nil {
			t.Fatal(err)
		}
		f.sync(t)
		f.statusOf(t, "data", QuotaStatusFailed, v1alpha1.ReasonFilesystemUnavailable)
		f.wantCounts(t, 0, 0, map[string]int{v1alpha1.ReasonFilesystemUnavailable: 1})
	})

	t.Run("limits not enforced", func(t *testing.T) {
		f := newEnforceFixture(t, quota.FSTypeXFS, "data")
		f.sync(t)
		f.statusOf(t, "data", QuotaStatusApplied, "")
		failingBlockSize(t, 0)
		f.set(enforceOff)
		f.sync(t)
		f.statusOf(t, "data", QuotaStatusFailed, v1alpha1.ReasonLimitsNotEnforced)
		f.wantCounts(t, 0, 0, map[string]int{v1alpha1.ReasonLimitsNotEnforced: 1})
	})

	t.Run("directory on another node", func(t *testing.T) {
		f := newEnforceFixture(t, quota.FSTypeXFS)
		f.addPV(t, "other", "other", 1)
		if err := os.Remove(filepath.Join(f.a.nfsBasePath, "other")); err != nil {
			t.Fatal(err)
		}
		failingBlockSize(t, 0)
		if err := f.a.ensureQuota(context.Background(), f.pv(t, "other"), 0); err != nil {
			t.Errorf("ensureQuota = %v, want the PV skipped", err)
		}
		f.sync(t)
		f.statusOf(t, "other", "", "")
		f.wantCounts(t, 0, 0, nil)
	})

	t.Run("unsafe path", func(t *testing.T) {
		f := newEnforceFixture(t, quota.FSTypeXFS)
		f.addPV(t, "root", ".", 1)
		failingBlockSize(t, 0)
		f.sync(t)
		f.statusOf(t, "root", QuotaStatusFailed, v1alpha1.ReasonUnsafePath)
		f.wantCounts(t, 0, 0, map[string]int{v1alpha1.ReasonUnsafePath: 1})
	})

	t.Run("overlapping path", func(t *testing.T) {
		f := newEnforceFixture(t, quota.FSTypeXFS)
		f.addPV(t, "outer", "outer", 1)
		f.addPV(t, "inner", "outer/inner", 1)
		failingBlockSize(t, 0)
		f.sync(t)
		f.statusOf(t, "outer", QuotaStatusFailed, v1alpha1.ReasonPathOverlap)
		f.statusOf(t, "inner", "", "")
	})

	t.Run("StorageClass binding by basename", func(t *testing.T) {
		f := newEnforceFixture(t, quota.FSTypeXFS)
		f.addPV(t, "bound", "bound", 1, func(pv *v1.PersistentVolume) { pv.Spec.NFS.Path = "/elsewhere/bound" })
		failingBlockSize(t, 0)
		winner := &v1alpha1.QuotaPolicy{Spec: v1alpha1.QuotaPolicySpec{
			Selector: v1alpha1.QuotaPolicySelector{StorageClassNames: []string{"fast"}},
		}}
		err := f.a.ensureQuotaWith(context.Background(), f.pv(t, "bound"), 0, &policyAttempt{winner: winner})
		if !errors.Is(err, errStorageClassBindingPathFallback) {
			t.Fatalf("err = %v, want the binding rejected", err)
		}
		f.statusOf(t, "bound", QuotaStatusFailed, v1alpha1.ReasonStorageClassBindingPathFallbackRejected)
	})

	// The watch path: a refusal for enforcement leaves the queue, the periodic
	// sync rechecks it.
	t.Run("watch drops a volume that is not enforced", func(t *testing.T) {
		f := newEnforceFixture(t, quota.FSTypeXFS)
		f.addPV(t, "data", "data", 1)
		failingBlockSize(t, 0)
		f.set(enforceOff)
		f.a.refreshEnforcement()
		rq := newPVReconcileQueue(f.a, 1)
		defer rq.queue.ShutDown()
		rq.enqueue(f.pv(t, "data"), 0)
		key, _ := rq.queue.Get()
		rq.process(context.Background(), key)
		if n := rq.queue.NumRequeues(key); n != 0 {
			t.Errorf("requeues = %d, want the item dropped", n)
		}
		f.statusOf(t, "data", QuotaStatusFailed, v1alpha1.ReasonLimitsNotEnforced)
	})
}

// The block size is that of the quota path's filesystem, whatever it is.
func TestXFSBlockSizeOfQuotaPath(t *testing.T) {
	for block, held := range map[int64]string{1024: "1999872", 65536: "2031616"} {
		t.Run(held, func(t *testing.T) {
			runner, state := xfsHappyRunnerWithState()
			state.blockSize = block
			withFakeRunner(t, runner)
			a, _, _ := sizedVolume(t, decimalSize)
			quotaPath := t.TempDir()
			a.SetQuotaPath(quotaPath)
			t.Cleanup(quota.SetBlockSizeReaderForTesting(func(path string) (int64, error) {
				if path != quotaPath {
					t.Errorf("block size asked of %q, want the quota path %q", path, quotaPath)
				}
				return block, nil
			}))

			pv := syncVolume(t, a)
			if got := pv.Annotations[AnnotationQuotaStatus]; got != QuotaStatusApplied {
				t.Fatalf("status = %q, want applied", got)
			}
			if got := pv.Annotations[AnnotationEnforcedLimitBytes]; got != held {
				t.Errorf("enforced-limit-bytes = %q, want %s", got, held)
			}
		})
	}
}

// Usage between the size asked for and the limit held is within the limit:
// neither guard may read the request as smaller than that usage.
const usageBetween = 2_002_000

// A restart finds the limit it is about to ask for, so it is no shrink, also
// where the report's row cannot be taken for the directory's. A shrink would
// measure the directory, which here holds more than the limit.
func TestXFSDecimalSizeRestartIsNoShrink(t *testing.T) {
	runner, state := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)
	a, _, _ := sizedVolume(t, decimalSize)
	syncVolume(t, a)
	state.setUsedBytes(usageBetween)
	data := filepath.Join(a.nfsPathToLocal(decimalNFSPath), "data")
	if err := os.WriteFile(data, make([]byte, 2*decimalSize), 0o600); err != nil {
		t.Fatal(err)
	}

	next := restartedXFS(a)
	t.Cleanup(quota.SetProjectIDReaderForTesting(func(string) (uint32, error) { return 0, nil }))
	pv := syncVolume(t, next)
	if got := pv.Annotations[AnnotationQuotaStatus]; got != QuotaStatusApplied {
		t.Errorf("status = %q (%s), want applied", got, pv.Annotations[AnnotationQuotaStatusReason])
	}
}

// A directory with no limit yet holding less than the limit it will get is no
// brownfield suspect, so what it holds later does not stop the first apply.
func TestXFSDecimalSizeIsNoBrownfieldSuspect(t *testing.T) {
	runner, state := xfsHappyRunnerWithState()
	withFakeRunner(t, runner)
	a, pv, _ := sizedVolume(t, decimalSize)
	path := a.nfsPathToLocal(decimalNFSPath)
	id := a.hashProjectName(a.getProjectName(pv))
	write := func(file, line string) {
		if err := os.WriteFile(file, []byte(line+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(a.projectsFile, fmt.Sprintf("%d:%s", id, path))
	write(a.projidFile, fmt.Sprintf("%s:%d", a.getProjectName(pv), id))
	state.applied = map[string]int64{fmt.Sprint(id): 0} // usage, no limit
	state.setUsedBytes(usageBetween)
	a.primeAppliedQuotasFromDiskOnce()
	state.setUsedBytes(3 * decimalSize)

	got := syncVolume(t, a)
	if status := got.Annotations[AnnotationQuotaStatus]; status != QuotaStatusApplied {
		t.Errorf("status = %q (%s), want applied", status, got.Annotations[AnnotationQuotaStatusReason])
	}
}

// A takeover compares the retained data with the limit that will be held.
func TestXFSDecimalSizeTakeover(t *testing.T) {
	f := newEnforceFixture(t, quota.FSTypeXFS)
	decimal := func(pv *v1.PersistentVolume) {
		pv.Spec.Capacity[v1.ResourceStorage] = *resource.NewQuantity(decimalSize, resource.DecimalSI)
	}
	f.addPV(t, "pvc-1111", "ns/data", 1, decimal)
	f.sync(t)
	f.deletePV(t, "pvc-1111")
	f.state.setUsedBytes(usageBetween)
	f.addPV(t, "pvc-2222", "ns/data", 1, decimal)
	f.sync(t)
	f.statusOf(t, "pvc-2222", QuotaStatusApplied, "")
	f.wantMappings(t, "pvc-2222@ns/data")
}
