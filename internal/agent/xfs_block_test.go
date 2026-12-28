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
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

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
