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
	"slices"
	"strings"
	"testing"

	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// addSecondProject puts another volume, holding used bytes, on the report.
func (f *aboveLimit) addSecondProject(t *testing.T, used int64) {
	t.Helper()
	other := f.a.nfsPathToLocal("/exports/pvc-2")
	row := fmt.Sprintf("0/258 %d 0 %d none pvc-2\n", used, int64(8<<20))
	if f.a.fsType == quota.FSTypeExt4 {
		row = fmt.Sprintf("#999999      +- %d       0    8192       0     0     0\n", used/1024)
		for path, line := range map[string]string{
			f.a.projectsFile: "999999:" + other + "\n",
			f.a.projidFile:   "pv_other:999999\n",
		} {
			if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
				t.Fatalf("write %s: %v", path, err)
			}
		}
	}
	inner := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		out, err := inner(name, args...)
		if name == "repquota" || (name == "btrfs" && len(args) > 1 && args[1] == "show") {
			out = append(out, row...)
		}
		return out, err
	}
}

func TestUsageAboveLimitReadsOnlyThisVolume(t *testing.T) {
	for _, fsType := range []string{quota.FSTypeExt4, quota.FSTypeBtrfs} {
		for name, tc := range map[string]struct {
			own, other int64
			want       int
		}{
			"only the other is above": {0, 3 << 20, 0},
			"only this one is above":  {2 << 20, 0, 1},
		} {
			t.Run(fsType+"/"+name, func(t *testing.T) {
				f := newAboveLimit(t, fsType)
				f.addSecondProject(t, tc.other)
				f.usedByte = tc.own

				f.apply(t, 1<<20)

				f.wantReports(t, tc.want)
				for _, e := range f.rec.Events {
					if e.Reason == events.UsageAboveLimit && !strings.Contains(e.Message, fmt.Sprintf("holds %d bytes", tc.own)) {
						t.Errorf("event = %q, want %d bytes", e.Message, tc.own)
					}
				}
			})
		}
	}
}

func TestExt4UsageAboveLimitNotReportedWhenReadBackDisagrees(t *testing.T) {
	f := newAboveLimit(t, quota.FSTypeExt4)
	f.usedByte = 3 << 20
	inner := f.runner.fn
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		out, err := inner(name, args...)
		if name == "repquota" {
			// 2 MiB on disk where 1 MiB was set.
			out = []byte(strings.ReplaceAll(string(out), " 1024 ", " 2048 "))
		}
		return out, err
	}
	err := f.a.ensureQuota(context.Background(), f.pv, 1<<20)
	if !errors.Is(err, errQuotaVerificationFailed) || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("err = %v, want a limit mismatch", err)
	}
	f.wantReports(t, 0)
}

// A withheld change is reported only if the limit in force is applied again:
// the report belongs to an apply, and its figure is the limit applied.
func TestUsageAboveLimitWhenTheLimitIsWithheld(t *testing.T) {
	for name, tc := range map[string]struct {
		reapply bool
		want    int
	}{"left alone": {false, 0}, "applied again": {true, 1}} {
		t.Run(name, func(t *testing.T) {
			f := newAboveLimit(t, quota.FSTypeXFS)
			f.apply(t, 2<<20)
			f.usedByte = 3 << 20
			if tc.reapply {
				f.a.requireReapply(f.path)
			}
			before := len(f.runner.callsSnapshot())

			err := f.a.ensureQuotaWith(context.Background(), f.pv, 1<<20, &policyAttempt{unknown: true})

			if !errors.Is(err, errPolicyUnavailable) {
				t.Fatalf("err = %v, want errPolicyUnavailable", err)
			}
			limited := slices.ContainsFunc(f.runner.callsSnapshot()[before:], func(c fakeCall) bool {
				return len(c.args) > 2 && strings.HasPrefix(c.args[2], "limit ")
			})
			if limited != tc.reapply {
				t.Fatalf("limit command run = %v, want %v", limited, tc.reapply)
			}
			f.wantReports(t, tc.want)
			for _, e := range f.rec.Events {
				if e.Reason == events.UsageAboveLimit && !strings.Contains(e.Message, "limit of 2097152 bytes") {
					t.Errorf("event = %q, want the 2 MiB in force", e.Message)
				}
			}
		})
	}
}
