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

package status

import (
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"
)

func table(dirs []DirUsage, pvs []PVStatus) string {
	var b strings.Builder
	writeDirTable(&b, dirs, pvs, false)
	return b.String()
}

func TestDirTableWithoutPVDataIsUnchanged(t *testing.T) {
	got := table([]DirUsage{{Path: "/e/a", Used: 1, Quota: 10, QuotaPct: 10}}, nil)
	if strings.Contains(got, "FAILED") || strings.Contains(got, "ENFORCED") {
		t.Errorf("table = %s", got)
	}
}

func TestDirTableShowsFailureReason(t *testing.T) {
	dirs := []DirUsage{{Path: "/e/big", Used: 100}, {Path: "/e/bad", Used: 1, Quota: 10, QuotaPct: 10}}
	got := table(dirs, []PVStatus{
		{PVName: "pv-bad", Path: "/e/bad", Failed: true, Reason: "LimitsNotEnforced", EnforcedBytes: 2048},
		{PVName: "pv-gone", Path: "/e/gone", Failed: true},
		{PVName: "pv-second", Path: "/e/bad", Failed: true, Reason: "x\x1b[2J\ty"},
		{PVName: "pv-out", Failed: true, Reason: "EnforcementFailed"},
	})
	lines := strings.Split(strings.TrimSpace(got), "\n")
	if len(lines) != 6 || !strings.Contains(lines[0], "STATUS") || !strings.Contains(lines[0], "ENFORCED") {
		t.Fatalf("table = %s", got)
	}
	for _, want := range [][]string{
		{"bad ", "FAILED", "LimitsNotEnforced", "2.0 KiB"},
		{"gone ", "FAILED", "EnforcementFailed"},
		{"bad ", "FAILED", "x?[2J?y"},
		{"(pv-out)", "FAILED"},
		{"big ", "no quota"},
	} {
		found := false
		for _, line := range lines[1:] {
			all := true
			for _, part := range want {
				all = all && strings.Contains(line, part)
			}
			found = found || all
		}
		if !found {
			t.Errorf("no line with %q in\n%s", want, got)
		}
	}
	if strings.Contains(got, "\x1b") || !strings.HasPrefix(lines[len(lines)-1], "big") {
		t.Errorf("failed rows come first and control bytes are removed:\n%q", got)
	}
}

func TestDirTableFitsInHundredColumns(t *testing.T) {
	var dirs []DirUsage
	var pvs []PVStatus
	for i, reason := range []string{"LimitsNotEnforced", "UnsafeShrinkRejected", "EnforcementFailed",
		"FilesystemUnavailable", "PolicyUnavailable", "ProjectIDExhausted", "StorageClassBindingPathFallbackRejected"} {
		path := fmt.Sprintf("/e/pvc-%d0000000-1111-2222-3333-444444444444", i)
		dirs = append(dirs, DirUsage{Path: path, Used: 1023 << 20, Quota: 1 << 30, QuotaPct: 99.9})
		pvs = append(pvs, PVStatus{PVName: fmt.Sprintf("pv-%d", i), Path: path, Failed: true, Reason: reason, EnforcedBytes: 512 << 20})
	}
	got := table(dirs, pvs)
	for _, line := range strings.Split(got, "\n") {
		if n := utf8.RuneCountInString(line); n > 100 {
			t.Errorf("%d columns: %q", n, line)
		}
	}
	for _, want := range []string{"ENFORCED", "512.0 MiB", "1023.0 MiB", "1.0 GiB", "99.9%", "FAILED StorageClassBindingPathFallbackRejected"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
}

// The enforced limit is worth a column only where it differs from the quota.
func TestDirTableOmitsAnEnforcedLimitEqualToTheQuota(t *testing.T) {
	dirs := []DirUsage{{Path: "/e/a", Used: 1, Quota: 1024, QuotaPct: 1}}
	got := table(dirs, []PVStatus{{PVName: "pv", Path: "/e/a", EnforcedBytes: 1024}})
	if strings.Contains(got, "ENFORCED") {
		t.Errorf("table = %s", got)
	}
}
