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
	"strings"
	"testing"
)

func table(dirs []DirUsage, pvs []PVStatus) string {
	var b strings.Builder
	writeDirTable(&b, dirs, pvs, false)
	return b.String()
}

func TestDirTableWithoutPVDataIsUnchanged(t *testing.T) {
	got := table([]DirUsage{{Path: "/e/a", Used: 1, Quota: 10, QuotaPct: 10}}, nil)
	if strings.Contains(got, "STATUS REASON") || strings.Contains(got, "ENFORCED") {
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
	if len(lines) != 6 || !strings.Contains(lines[0], "STATUS REASON") || !strings.Contains(lines[0], "ENFORCED") {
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
