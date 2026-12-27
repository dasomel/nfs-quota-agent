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

package quota

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGetLimits(t *testing.T) {
	const xfsRows = "Project ID Used Soft Hard Warn/Grace\n#0 4 0 0 00\nvol 0 0 1048576 00\n"
	const ext4Rows = "Project used soft hard grace used soft hard\n---\n#0 -- 4 0 0 0 0 0\nvol -- 0 0 1048576 0 0 0\n"
	for fsType, tc := range map[string]struct {
		get    func(string, string, string) (LimitReport, error)
		rows   string
		byID   string
		noHard string
	}{
		"xfs":  {GetXFSLimits, xfsRows, "#9 0 0 4 00\n", "#9 8 0 0 00\n"},
		"ext4": {GetExt4Limits, ext4Rows, "#9 -- 0 0 4 0 0 0\n", "#9 -- 8 0 0 0 0 0\n"},
	} {
		t.Run(fsType, func(t *testing.T) {
			dir := t.TempDir()
			projects, projid := filepath.Join(dir, "projects"), filepath.Join(dir, "projid")
			output := tc.rows
			var runErr error
			r := &fakeRunner{fn: func(string, ...string) ([]byte, error) { return []byte(output), runErr }}
			withFakeRunner(t, r)
			get := func() LimitReport {
				t.Helper()
				report, err := tc.get("/data", projects, projid)
				if err != nil {
					t.Fatal(err)
				}
				return report
			}
			write := func(path, content string) {
				t.Helper()
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			if got := get(); !got.Hidden {
				t.Errorf("no mappings, a named limit: %+v", got)
			}
			output = tc.byID
			if got := get(); !got.Hidden {
				t.Errorf("no mappings, a numbered limit: %+v", got)
			}
			output = tc.noHard
			if got := get(); got.Hidden {
				t.Errorf("no mappings, no limit anywhere: %+v", got)
			}
			write(projects, "5:/data/vol\n")
			write(projid, "vol:5\n")
			output = tc.rows + tc.byID
			if got := get(); got.Hidden || got.ByPath["/data/vol"] != 1<<30 {
				t.Errorf("mapped, with a leftover: %+v", got)
			}
			write(projid, "")
			if got := get(); !got.Hidden {
				t.Errorf("projid empty, a name it cannot place: %+v", got)
			}
			if len(r.calls) != 5 {
				t.Errorf("commands = %d, want one per call", len(r.calls))
			}

			runErr = errors.New("exit status 1")
			if _, err := tc.get("/data", projects, projid); err == nil {
				t.Errorf("report failure ignored")
			}
			runErr = nil
			for _, unreadable := range []string{projects, projid} {
				write(projects, "")
				write(projid, "")
				if err := os.Remove(unreadable); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(unreadable, 0o755); err != nil {
					t.Fatal(err)
				}
				if _, err := tc.get("/data", projects, projid); err == nil {
					t.Errorf("unreadable %s ignored", unreadable)
				}
				if err := os.Remove(unreadable); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := tc.get("/da ta", projects, projid); err == nil {
				t.Errorf("unvalidated path")
			}
		})
	}
}

func TestGetExt4ProjectHardLimit(t *testing.T) {
	for label, tc := range map[string]struct {
		rows   string
		limit  uint64
		listed bool
	}{
		"by name":            {"vol -- 4 0 100 1 0 0\n", 102400, true},
		"by id":              {"#9 +- 4 0 100 1 0 0\n", 102400, true},
		"listed, no limit":   {"vol -- 4 0 0 1 0 0\n", 0, true},
		"another project":    {"other -- 4 0 100 1 0 0\n#8 -- 4 0 100 1 0 0\n", 0, false},
		"header and nothing": {"Project used soft hard grace used soft hard\n---\n", 0, false},
	} {
		t.Run(label, func(t *testing.T) {
			withFakeRunner(t, &fakeRunner{fn: func(string, ...string) ([]byte, error) { return []byte(tc.rows), nil }})
			limit, listed, err := GetExt4ProjectHardLimit("/data", "9", "vol")
			if err != nil || limit != tc.limit || listed != tc.listed {
				t.Fatalf("= %d, %v, %v; want %d, %v", limit, listed, err, tc.limit, tc.listed)
			}
		})
	}
	withFakeRunner(t, &fakeRunner{fn: func(string, ...string) ([]byte, error) { return nil, errors.New("exit status 1") }})
	if _, _, err := GetExt4ProjectHardLimit("/data", "9", "vol"); err == nil {
		t.Fatal("want the repquota error")
	}
}

// A row of the project that does not give its hard limit is an error, not a
// project without a limit.
func TestGetExt4ProjectHardLimitFailsOnAnUnreadableRow(t *testing.T) {
	for label, row := range map[string]string{
		"not a number":          "vol -- 4 0 none 1 0 0",
		"by id, not a number":   "#9 +- 4 0 - 1 0 0",
		"too few columns":       "vol -- 4 0",
		"by id, too few":        "#9-- 4",
		"beside a readable row": "vol -- 4 0 100 1 0 0\n#9 -- 4 0",
		"control characters":    "vol \x1b[31m " + strings.Repeat("x", 4096),
	} {
		t.Run(label, func(t *testing.T) {
			withFakeRunner(t, &fakeRunner{fn: func(string, ...string) ([]byte, error) { return []byte(row + "\n"), nil }})
			_, _, err := GetExt4ProjectHardLimit("/data", "9", "vol")
			if err == nil || !strings.Contains(err.Error(), "cannot read the hard limit of project 9") {
				t.Fatalf("err = %v", err)
			}
			if msg := err.Error(); len(msg) > 400 || strings.ContainsAny(msg, "\x1b\n") {
				t.Errorf("row not bounded or escaped: %q", msg)
			}
		})
	}
	// Other projects' rows are not this one's.
	withFakeRunner(t, &fakeRunner{fn: func(string, ...string) ([]byte, error) { return []byte("other -- 4\n#90 -- 4\nvol2 -- 4\n"), nil }})
	if _, listed, err := GetExt4ProjectHardLimit("/data", "9", "vol"); err != nil || listed {
		t.Fatalf("listed = %v, err = %v", listed, err)
	}
}

func TestCheckedReadBacksFailOnToolErrors(t *testing.T) {
	const extDenied = "repquota: Cannot get quota for project 9 from kernel on /dev/loop0: Operation not permitted\n"
	restore := SetCommandRunnerForTesting(outputRunner(extDenied))
	defer restore()
	var toolErr *ToolError
	if _, err := GetExt4LimitsChecked("/data", "/none/projects", "/none/projid"); !errors.As(err, &toolErr) {
		t.Errorf("GetExt4LimitsChecked err = %v", err)
	}
	if _, _, err := GetExt4ProjectHardLimit("/data", "9", "vol"); !errors.As(err, &toolErr) {
		t.Errorf("GetExt4ProjectHardLimit err = %v", err)
	}
	if _, err := GetExt4Limits("/data", "/none/projects", "/none/projid"); err != nil {
		t.Errorf("GetExt4Limits err = %v, want unchanged", err)
	}

	defer SetCommandRunnerForTesting(outputRunner("XFS_GETQUOTA: Operation not permitted\n"))()
	if _, _, err := GetXFSProjectHardLimitChecked("/data", 9); !errors.As(err, &toolErr) {
		t.Errorf("GetXFSProjectHardLimitChecked err = %v", err)
	}
	if _, _, err := GetXFSProjectHardLimit("/data", 9); err != nil {
		t.Errorf("GetXFSProjectHardLimit err = %v, want unchanged", err)
	}
}
