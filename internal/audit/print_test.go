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

package audit

import (
	"io"
	"os"
	"strings"
	"testing"
)

func printed(t *testing.T, format string, entries []Entry) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = stdout }()
	PrintEntries(entries, format)
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// A pv_deleted entry left the limit on disk, which "DELETE OK" alone does not
// say; and a directory name may hold terminal control characters.
func TestPrintEntriesShowsReasonAndQuotesPaths(t *testing.T) {
	entries := []Entry{
		{Action: ActionDelete, PVName: "pv1", Path: "/export/a\x1b[2J\nforged", Reason: ReasonPVDeleted, Success: true},
		{Action: ActionDelete, Path: "/export/b", Reason: ReasonPathTakenOver, ReplacedByPV: "pv2", Success: true},
		{Action: ActionCleanup, Path: "/export/" + strings.Repeat("x", 60) + "\x1b", Success: false},
	}
	for _, format := range []string{"table", "text"} {
		out := printed(t, format, entries)
		for _, want := range []string{"reason=pv_deleted", "reason=path_taken_over", "replaced_by_pv=pv2", `a\x1b[2J\nforged`} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: no %q in\n%q", format, want, out)
			}
		}
		if strings.Contains(out, "\x1b") || strings.Contains(out, "\nforged") {
			t.Errorf("%s: control characters printed: %q", format, out)
		}
	}
}
