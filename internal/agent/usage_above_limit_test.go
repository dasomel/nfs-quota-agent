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
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// aboveLimit is one volume on a stubbed filesystem whose report shows
// usedBytes for it (#311).
type aboveLimit struct {
	a        *QuotaAgent
	pv       *v1.PersistentVolume
	client   *fake.Clientset
	rec      *events.Fake
	runner   *fakeRunner
	path     string
	usedByte int64
}

func newAboveLimit(t *testing.T, fsType string) *aboveLimit {
	t.Helper()
	f := &aboveLimit{}
	f.a, f.pv, f.client = ensureQuotaFixture(t, 1)
	f.a.fsType = fsType
	f.path = f.a.nfsPathToLocal("/exports/pvc-1")
	f.rec = events.NewFake(0)
	f.a.SetEventRecorder(f.rec)

	switch fsType {
	case quota.FSTypeXFS:
		runner, state := xfsHappyRunnerWithState()
		inner := runner.fn
		runner.fn = func(name string, args ...string) ([]byte, error) {
			state.setUsedBytes(f.usedByte)
			return inner(name, args...)
		}
		f.runner = runner
	case quota.FSTypeExt4:
		runner := ext4HappyRunner()
		inner := runner.fn
		runner.fn = func(name string, args ...string) ([]byte, error) {
			out, err := inner(name, args...)
			if name == "repquota" {
				out = []byte(strings.ReplaceAll(string(out), "--       0", fmt.Sprintf("+- %d", f.usedByte/1024)))
			}
			return out, err
		}
		f.runner = runner
	case quota.FSTypeBtrfs:
		var limit string
		f.runner = &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			if name == "btrfs" && args[0] == "qgroup" && args[1] == "limit" {
				limit = args[2]
			}
			if name == "btrfs" && args[0] == "qgroup" && args[1] == "show" {
				return fmt.Appendf(nil, "qgroupid rfer excl max_rfer max_excl path\n-------- ---- ---- -------- -------- ----\n0/257 %d 0 %s none pvc-1\n", f.usedByte, limit), nil
			}
			return nil, nil
		}}
	}
	withFakeRunner(t, f.runner)
	return f
}

func (f *aboveLimit) apply(t *testing.T, sizeBytes int64) {
	t.Helper()
	if err := f.a.ensureQuota(context.Background(), f.pv, sizeBytes); err != nil {
		t.Fatalf("ensureQuota: %v", err)
	}
}

func (f *aboveLimit) wantReports(t *testing.T, want int) {
	t.Helper()
	if got := f.rec.Count(f.pv.Name, events.UsageAboveLimit); got != want {
		t.Errorf("UsageAboveLimit events = %d, want %d (%+v)", got, want, f.rec.Events)
	}
	if got := f.a.UsageAboveLimit(); got != int64(want) {
		t.Errorf("UsageAboveLimit() = %d, want %d", got, want)
	}
}

// Not a multiple of 1024: XFS and ext4 enforce 1 MiB, btrfs the full size.
const unevenSize = 1<<20 + 500

func TestFirstApplyOverUsageIsAppliedAndReported(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4, quota.FSTypeBtrfs} {
		enforced := int64(1 << 20)
		if fsType == quota.FSTypeBtrfs {
			enforced = unevenSize
		}
		for _, tc := range []struct {
			name string
			used int64
			want int
		}{
			{"empty", 0, 0},
			{"below", enforced - 1024, 0},
			{"equal", enforced, 0},
			{"one KB above", enforced + 1024, 1},
		} {
			t.Run(fsType+"/"+tc.name, func(t *testing.T) {
				f := newAboveLimit(t, fsType)
				f.usedByte = tc.used
				logs := captureLogs(t)

				f.apply(t, unevenSize)

				got := boundPVStatus(t, f.client, f.pv.Name)
				if got != QuotaStatusApplied {
					t.Errorf("status = %q, want applied", got)
				}
				f.wantReports(t, tc.want)
				line := "Quota limit applied below current usage"
				if has := strings.Contains(logs.String(), line); has != (tc.want == 1) {
					t.Errorf("log line present = %v, logs:\n%s", has, logs.String())
				}
				if tc.want == 0 {
					return
				}
				for _, part := range []string{"level=WARN", "pv=pv-1", "path=" + f.path,
					"usageBytes=" + strconv.FormatInt(tc.used, 10), "enforcedBytes=" + strconv.FormatInt(enforced, 10)} {
					if !strings.Contains(logs.String(), part) {
						t.Errorf("log lacks %q:\n%s", part, logs.String())
					}
				}
				for _, e := range f.rec.Events {
					if e.Reason == events.UsageAboveLimit && (e.EventType != events.TypeWarning ||
						!strings.Contains(e.Message, fmt.Sprintf("%d bytes", tc.used))) {
						t.Errorf("event = %+v", e)
					}
				}
			})
		}
	}
}

func TestUsageAboveLimitClearsAtTheNextApply(t *testing.T) {
	f := newAboveLimit(t, quota.FSTypeXFS)
	f.usedByte = 2 << 20
	f.apply(t, 1<<20)
	f.wantReports(t, 1)

	f.apply(t, 1<<20) // cached: no apply, no new report
	f.wantReports(t, 1)

	f.apply(t, 4<<20)
	f.wantReports(t, 1)
}

// A limit that the read-back does not confirm is not reported as in force.
func TestUsageAboveLimitNotReportedWhenReadBackDisagrees(t *testing.T) {
	f := newAboveLimit(t, quota.FSTypeXFS)
	inner := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if len(args) > 2 && strings.HasPrefix(args[2], "report") {
			id := strings.Fields(args[2])
			return fmt.Appendf(nil, "#%s 4096 0 7 00 [------]\n", id[len(id)-1]), nil
		}
		return inner(name, args...)
	}
	if err := f.a.ensureQuota(context.Background(), f.pv, 1<<20); !errors.Is(err, errQuotaVerificationFailed) {
		t.Fatalf("err = %v, want a verification failure", err)
	}
	f.wantReports(t, 0)
}

// A shrink-guard refusal (directory under a limit) is not reported as above
// limit.
func TestStartupGuardRefusalIsNotReportedAsAboveLimit(t *testing.T) {
	f := newAboveLimit(t, quota.FSTypeXFS)
	if err := os.WriteFile(filepath.Join(f.path, "data"), make([]byte, 2<<20), 0o600); err != nil {
		t.Fatal(err)
	}
	underLimits(t, f.a, f.runner, f.pv)
	f.a.priorUsageFromDisk[f.path] = 2 << 20
	f.a.usageWalkTimeout = time.Minute
	inner := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if len(args) > 2 && args[2] == "report -p -b" {
			return nil, nil
		}
		return inner(name, args...)
	}

	if err := f.a.ensureQuota(context.Background(), f.pv, 1<<20); !errors.Is(err, errUnsafeShrink) {
		t.Fatalf("err = %v, want errUnsafeShrink", err)
	}
	if got := f.rec.Count(f.pv.Name, events.QuotaShrinkRejected); got != 1 {
		t.Errorf("QuotaShrinkRejected events = %d, want 1", got)
	}
	f.wantReports(t, 0)
}

// The report reuses the read-back: these are the commands an apply ran before.
func TestUsageAboveLimitRunsNoExtraCommand(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeXFS, quota.FSTypeExt4, quota.FSTypeBtrfs} {
		t.Run(fsType, func(t *testing.T) {
			f := newAboveLimit(t, fsType)
			f.usedByte = 2 << 20
			f.apply(t, 1<<20)

			base := f.a.quotaPath
			id := strconv.FormatUint(uint64(f.a.hashProjectName(f.a.getProjectName(f.pv))), 10)
			want := map[string][]string{
				quota.FSTypeXFS: {
					"xfs_quota -x -c limit -p bhard=1024k " + id + " " + base,
					"xfs_quota -x -c project -s -p " + f.path + " " + id + " " + base,
					"xfs_quota -x -c report -p -b -n -L " + id + " -U " + id + " " + base,
				},
				quota.FSTypeExt4: {
					"setquota -P " + id + " 0 1024 0 0 " + base,
					"chattr -R +P -p " + id + " " + f.path,
					"repquota -P " + base,
				},
				quota.FSTypeBtrfs: {
					"btrfs subvolume show " + f.path,
					"btrfs qgroup limit 1048576 " + f.path,
					"btrfs qgroup show -re --raw " + base,
				},
			}[fsType]
			var got []string
			for _, c := range f.runner.callsSnapshot() {
				got = append(got, c.name+" "+strings.Join(c.args, " "))
			}
			if !slices.Equal(got, want) {
				t.Errorf("commands:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		})
	}
}

func captureLogs(t *testing.T) *strings.Builder {
	t.Helper()
	logs := &strings.Builder{}
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

func boundPVStatus(t *testing.T, client *fake.Clientset, name string) string {
	t.Helper()
	pv, err := client.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pv: %v", err)
	}
	return pv.Annotations[AnnotationQuotaStatus]
}

// A request under 1 KiB is enforced as 1 KiB on XFS, so 1 KiB used is not above it.
func TestUsageAboveLimitComparesTheEnforcedValue(t *testing.T) {
	f := newAboveLimit(t, quota.FSTypeXFS)
	f.usedByte = 1024
	f.apply(t, 500)
	f.wantReports(t, 0)
}
