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
	"strings"
	"testing"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// The limits of the fixture's 1 MB volumes and of a 500 kB request, in KiB
// steps as XFS holds them.
const (
	inForce = int64(976 * 1024)
	smaller = int64(488 * 1024)
)

func (f *mappedFixture) pv(t *testing.T, name string) *v1.PersistentVolume {
	t.Helper()
	pv, err := f.client.CoreV1().PersistentVolumes().Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	return pv
}

// limitsKiB is the hard limits set since the fixture's first applies.
func (f *mappedFixture) limitsKiB(skip int) []string {
	var limits []string
	for _, c := range f.runner.callsSnapshot() {
		if c.name == "xfs_quota" && len(c.args) > 2 && strings.HasPrefix(c.args[2], "limit ") {
			for _, field := range strings.Fields(c.args[2]) {
				if kb, ok := strings.CutPrefix(field, "bhard="); ok {
					limits = append(limits, kb)
				}
			}
		}
	}
	return limits[skip:]
}

// shrinkLost asks for 500 kB of a 1 MB volume holding used bytes, whose
// projects line is gone.
func shrinkLost(t *testing.T, used int64) (*mappedFixture, *events.Fake) {
	t.Helper()
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked"); return 0, nil }
	f.state.setUsedBytes(used)
	rec := events.NewFake(30 * time.Second)
	f.a.SetEventRecorder(rec)
	setCapacity(t, f.a, "pv-0", 500_000)
	f.write(t, f.a.projectsFile, "")
	return f, rec
}

func (f *mappedFixture) restores(t *testing.T) (restores []audit.Entry) {
	t.Helper()
	for _, e := range readAuditEntries(t, f.auditPath) {
		if e.Reason == "mapping_restored" {
			restores = append(restores, e)
		}
	}
	return restores
}

// The first sync refuses as for any path without a row. The second restores
// the line with the limit in force and then judges the request by what the
// kernel counts.
func TestLostMappingShrink(t *testing.T) {
	for name, tc := range map[string]struct {
		used    int64
		applied bool
		limits  string
	}{
		"covered":     {used: 100 * 1024, applied: true, limits: "976k 488k"},
		"not covered": {used: 800 * 1024, limits: "976k"},
	} {
		t.Run(name, func(t *testing.T) {
			f, rec := shrinkLost(t, tc.used)
			f.sync(t)
			pv := f.pv(t, "pv-0")
			err := f.a.ensureQuota(context.Background(), pv, 0)
			if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "no row in the quota report") ||
				!strings.Contains(err.Error(), "full sync restores it") {
				t.Fatalf("err = %v, want refused over the missing row", err)
			}
			if got := f.limitsKiB(1); len(got) != 0 {
				t.Fatalf("limits set in the first sync: %v", got)
			}

			f.sync(t)
			if got := strings.Join(f.limitsKiB(1), " "); got != tc.limits {
				t.Fatalf("limits = %q, want %q", got, tc.limits)
			}
			if got := f.read(t, f.a.projectsFile); got != f.projects {
				t.Fatalf("projects = %q, want %q", got, f.projects)
			}
			restores := f.restores(t)
			if len(restores) != 1 || !restores[0].Success || restores[0].Action != audit.ActionUpdate ||
				restores[0].OldQuota != inForce || restores[0].NewQuota != inForce {
				t.Fatalf("restore entries = %+v", restores)
			}
			status := f.pv(t, "pv-0").Annotations
			entry := f.a.appliedQuotas[f.paths[0]]
			if tc.applied {
				if status[AnnotationQuotaStatus] != QuotaStatusApplied || entry.enforcedBytes != smaller {
					t.Fatalf("status = %v, entry = %+v", status, entry)
				}
				if got := rec.Count("pv-0", events.QuotaApplied); got != 1 {
					t.Fatalf("QuotaApplied events = %d, want 1 for the requested size", got)
				}
				return
			}
			if status[AnnotationQuotaStatus] != QuotaStatusFailed || status[AnnotationQuotaStatusReason] != "UnsafeShrinkRejected" ||
				entry.enforcedBytes != inForce {
				t.Fatalf("status = %v, entry = %+v", status, entry)
			}
			if got := rec.Count("pv-0", events.QuotaApplied); got != 0 {
				t.Fatalf("QuotaApplied events = %d for a restore", got)
			}
			// Announced for the missing row, then again with the figure.
			if got := strings.Count(f.logs.String(), "Refusing quota apply"); got != 2 {
				t.Fatalf("refusal warned %d times, want 2", got)
			}
			err = f.a.ensureQuota(context.Background(), f.pv(t, "pv-0"), 0)
			if !errors.Is(err, errUnsafeShrink) || !strings.Contains(err.Error(), "below current usage 800.0 KiB") {
				t.Fatalf("err = %v, want refused over the kernel's figure", err)
			}
			for range 3 {
				f.sync(t)
			}
			if got := strings.Join(f.limitsKiB(1), " "); got != tc.limits {
				t.Fatalf("limits = %q after more syncs", got)
			}
		})
	}
}

// The pass's report was read before the line came back, for another volume.
func TestLostMappingShrinkReadsUsageAgain(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 2)
	f.a.usageWalk = func(context.Context, string) (uint64, error) { t.Fatal("walked"); return 0, nil }
	f.state.setUsedBytes(200 * 1024)
	setCapacity(t, f.a, "pv-0", 100_000) // reads the report first, and is refused
	setCapacity(t, f.a, "pv-1", 500_000)
	first, _, _ := strings.Cut(f.projects, "\n") // pv-0's: applied first
	if !strings.HasSuffix(first, f.paths[0]) {
		t.Fatalf("projects = %q", f.projects)
	}
	f.write(t, f.a.projectsFile, first+"\n")
	f.sync(t)
	f.sync(t)
	if got := f.a.appliedQuotas[f.paths[1]].enforcedBytes; got != smaller {
		t.Fatalf("enforced = %d, want %d", got, smaller)
	}
}

// A restore that fails is an ordinary failed apply, and is tried again before
// the requested size.
func TestLostMappingRestoreFails(t *testing.T) {
	f, _ := shrinkLost(t, 100*1024)
	inner := f.runner.fn
	broken := true
	f.runner.fn = func(name string, args ...string) ([]byte, error) {
		if broken && len(args) > 2 && strings.HasPrefix(args[2], "limit ") {
			return nil, errors.New("limit failed")
		}
		return inner(name, args...)
	}
	f.sync(t)
	f.sync(t)
	f.sync(t)
	got := f.pv(t, "pv-0").Annotations[AnnotationQuotaStatusReason]
	if got != "EnforcementFailed" || f.a.appliedQuotas[f.paths[0]].enforcedBytes != inForce {
		t.Fatalf("reason = %q, entry = %+v", got, f.a.appliedQuotas[f.paths[0]])
	}
	if restores := f.restores(t); len(restores) != 2 || restores[0].Success {
		t.Fatalf("restore entries = %+v, want two failures", restores)
	}
	broken = false
	f.sync(t)
	if got := f.a.appliedQuotas[f.paths[0]].enforcedBytes; got != smaller {
		t.Fatalf("enforced = %d, want %d", got, smaller)
	}
}

// An entry that was to be applied again anyway is restored the same way.
func TestLostMappingOfAnEntryToApplyAgain(t *testing.T) {
	f, _ := shrinkLost(t, 100*1024)
	f.a.requireReapply(f.paths[0])
	f.sync(t)
	f.sync(t)
	if got := f.a.appliedQuotas[f.paths[0]].enforcedBytes; got != smaller {
		t.Fatalf("enforced = %d, want %d", got, smaller)
	}
}

// A grow or an unchanged size takes one apply.
func TestLostMappingGrowAppliesOnce(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	f.write(t, f.a.projectsFile, "")
	f.sync(t)
	setCapacity(t, f.a, "pv-0", 2_000_000)
	f.sync(t)
	if got := strings.Join(f.limitsKiB(1), " "); got != "1953k" {
		t.Fatalf("limits = %q, want one of 1953k", got)
	}
}

// A restore is a mutation even when the request after it is refused.
func TestLostMappingRestoreIsAMutation(t *testing.T) {
	f, _ := shrinkLost(t, 800*1024)
	for range 2 {
		c := &mappingCheck{missing: map[string]string{}}
		f.a.checkMapping(c, f.pv(t, "pv-0"), f.paths[0])
		f.a.finishMappingCheck(c)
	}
	mutated, err := f.a.ensureQuotaMutated(context.Background(), f.pv(t, "pv-0"), 0)
	if !mutated || !errors.Is(err, errUnsafeShrink) {
		t.Fatalf("mutated = %v, err = %v", mutated, err)
	}
}

// A directory replaced since the limit was applied is judged as after a
// restart: measured, and not given a limit it already exceeds.
func TestLostMappingReplacedDirectory(t *testing.T) {
	for name, tc := range map[string]struct {
		size     int
		capacity int64 // 0 keeps it
		applied  bool
	}{"larger": {5 * mib, 0, false}, "larger, smaller request": {5 * mib, 500_000, false}, "fits": {100, 0, true}} {
		t.Run(name, func(t *testing.T) {
			f := newMappedFixture(t, quota.FSTypeXFS, 1)
			recreate(t, f.paths[0], tc.size)
			if tc.capacity != 0 {
				setCapacity(t, f.a, "pv-0", tc.capacity)
			}
			f.write(t, f.a.projectsFile, "")
			for range 4 {
				f.sync(t)
			}
			status := f.pv(t, "pv-0").Annotations
			if tc.applied {
				f.want(t, 2, 1)
				f.wantRestored(t)
				return
			}
			f.want(t, 1, 1)
			if status[AnnotationQuotaStatusReason] != "UnsafeShrinkRejected" || f.read(t, f.a.projectsFile) != "" {
				t.Fatalf("status = %v, projects = %q", status, f.read(t, f.a.projectsFile))
			}
			setCapacity(t, f.a, "pv-0", 8*mib) // covers it: measured again at once
			f.sync(t)
			if got := f.pv(t, "pv-0").Annotations[AnnotationQuotaStatus]; got != QuotaStatusApplied {
				t.Fatalf("status = %q with a limit that covers it", got)
			}
		})
	}
}
