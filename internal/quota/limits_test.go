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
	"slices"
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
			write(projects, "12:/data/vol\n5:/data/vol\nbad:/data/vol\n7:/data/other\n")
			if got := get().IDs; !slices.Equal(got["/data/vol"], []uint32{5, 12}) || !slices.Equal(got["/data/other"], []uint32{7}) {
				t.Errorf("IDs = %v", got)
			}
			write(projects, "5:/data/vol\n")
			write(projid, "")
			if got := get(); !got.Hidden {
				t.Errorf("projid empty, a name it cannot place: %+v", got)
			}
			if len(r.calls) != 6 {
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
		"a name is no match": {"vol -- 4 0 100 1 0 0\n9 -- 4 0 100 1 0 0\n", 0, false},
		"by id":              {"#9 +- 4 0 100 1 0 0\n", 102400, true},
		"listed, no limit":   {"#9 -- 4 0 0 1 0 0\n", 0, true},
		"another project":    {"other -- 4 0 100 1 0 0\n#8 -- 4 0 100 1 0 0\n", 0, false},
		"header and nothing": {"Project used soft hard grace used soft hard\n---\n", 0, false},
	} {
		t.Run(label, func(t *testing.T) {
			withFakeRunner(t, &fakeRunner{fn: func(string, ...string) ([]byte, error) { return []byte(tc.rows + "\n\n"), nil }})
			limit, listed, err := GetExt4ProjectHardLimit("/data", "9")
			if err != nil || limit != tc.limit || listed != tc.listed {
				t.Fatalf("= %d, %v, %v; want %d, %v", limit, listed, err, tc.limit, tc.listed)
			}
		})
	}
	withFakeRunner(t, &fakeRunner{fn: func(string, ...string) ([]byte, error) { return nil, errors.New("exit status 1") }})
	if _, _, err := GetExt4ProjectHardLimit("/data", "9"); err == nil {
		t.Fatal("want the repquota error")
	}
}

// A row of the project that does not give its hard limit is an error, not a
// project without a limit.
func TestGetExt4ProjectHardLimitFailsOnAnUnreadableRow(t *testing.T) {
	for label, row := range map[string]string{
		"not a number":          "#9 -- 4 0 none 1 0 0",
		"by id, not a number":   "#9 +- 4 0 - 1 0 0",
		"too few columns":       "#9 -- 4 0",
		"by id, too few":        "#9-- 4",
		"beside a readable row": "#9 -- 4 0 100 1 0 0\n#9 -- 4 0",
		"control characters":    "#9 \x1b[31m " + strings.Repeat("x", 4096),
	} {
		t.Run(label, func(t *testing.T) {
			withFakeRunner(t, &fakeRunner{fn: func(string, ...string) ([]byte, error) { return []byte(row + "\n\n\n"), nil }})
			_, _, err := GetExt4ProjectHardLimit("/data", "9")
			if err == nil || !strings.Contains(err.Error(), "cannot read the hard limit of project 9") {
				t.Fatalf("err = %v", err)
			}
			if msg := err.Error(); len(msg) > 400 || strings.ContainsAny(msg, "\x1b\n") {
				t.Errorf("row not bounded or escaped: %q", msg)
			}
		})
	}
	// Other projects' rows are not this one's.
	withFakeRunner(t, &fakeRunner{fn: func(string, ...string) ([]byte, error) { return []byte("vol -- 4\n9 -- 4\n#90 -- 4\n\n\n"), nil }})
	if _, listed, err := GetExt4ProjectHardLimit("/data", "9"); err != nil || listed {
		t.Fatalf("listed = %v, err = %v", listed, err)
	}
}

// A usage that cannot be read is an error to the readers that return it, and
// nothing to those that return the limit alone.
func TestProjectReportFailsOnUnreadableUsage(t *testing.T) {
	for usage, readable := range map[string]bool{"4": true, "?": false, "-": false} {
		withFakeRunner(t, &fakeRunner{fn: func(name string, _ ...string) ([]byte, error) {
			if name == "repquota" {
				return []byte("#9 -- " + usage + " 0 100 1 0 0\n\n\n"), nil
			}
			return []byte("#9 " + usage + " 0 100 00 [------]\n"), nil
		}})
		for name, report := range map[string]func() (uint64, uint64, bool, error){
			"ext4": func() (uint64, uint64, bool, error) { return GetExt4ProjectReport("/data", "9") },
			"xfs":  func() (uint64, uint64, bool, error) { return GetXFSProjectReportChecked("/data", 9) },
		} {
			limit, used, listed, err := report()
			if readable && (err != nil || limit != 102400 || used != 4096 || !listed) ||
				!readable && (err == nil || !strings.Contains(err.Error(), "cannot read the usage of project 9")) {
				t.Errorf("%s, usage %q: %d, %d, %v, %v", name, usage, limit, used, listed, err)
			}
		}
		if limit, _, err := GetExt4ProjectHardLimit("/data", "9"); err != nil || limit != 102400 {
			t.Errorf("ext4 limit with usage %q: %d, %v", usage, limit, err)
		}
		if limit, _, err := GetXFSProjectHardLimitChecked("/data", 9); err != nil || limit != 102400 {
			t.Errorf("xfs limit with usage %q: %d, %v", usage, limit, err)
		}
	}
}

// Rows as repquota -P -n -v prints them on a real ext4 host.
func TestGetExt4ProjectHardLimitReadsByIDWithUnusedProjects(t *testing.T) {
	const output = "*** Report for project quotas on device /dev/loop0\n" +
		"Project         used    soft    hard  grace    used  soft  hard  grace\n" +
		"----------------------------------------------------------------------\n" +
		"#0        --      20       0       0              2     0     0\n" +
		"#1004     --       0       0   10240              0     0     0\n" +
		"#1005     +-    2048    1024   20480  6days       2     0     0\n" +
		"#1006     +-      12       0       0              3     2     0  6days\n\n\n"
	r := &fakeRunner{fn: func(string, ...string) ([]byte, error) { return []byte(output), nil }}
	withFakeRunner(t, r)
	for id, want := range map[string]uint64{"1004": 10240 * 1024, "1005": 20480 * 1024, "1006": 0} {
		limit, listed, err := GetExt4ProjectHardLimit("/data", id)
		if err != nil || !listed || limit != want {
			t.Errorf("#%s = %d, %v, %v; want %d listed", id, limit, listed, err, want)
		}
	}
	for _, call := range r.calls {
		if got := call.name + " " + strings.Join(call.args, " "); got != "repquota -P -n -v /data" {
			t.Errorf("argv = %q", got)
		}
	}
	// Cut off after a row: exit 0, no message, no blank lines.
	for _, cut := range []string{output[:strings.Index(output, "#1004")], strings.TrimSuffix(output, "\n\n"), ""} {
		var toolErr *ToolError
		withFakeRunner(t, &fakeRunner{fn: func(string, ...string) ([]byte, error) { return []byte(cut), nil }})
		if _, _, err := GetExt4ProjectHardLimit("/data", "7"); !errors.As(err, &toolErr) {
			t.Errorf("report cut off at %d bytes: err = %v", len(cut), err)
		}
	}
	if _, _, err := GetExt4ProjectHardLimit("/da ta", "9"); err == nil || len(r.calls) != 3 {
		t.Errorf("unvalidated path reached repquota: %v", err)
	}
}

// The agent's readers do not get the cleanup's flags.
func TestExt4ReadersKeepTheirRepquotaArgv(t *testing.T) {
	r := &fakeRunner{fn: func(string, ...string) ([]byte, error) { return []byte("#9 -- 4 0 100 1 0 0\n"), nil }}
	withFakeRunner(t, r)
	dir := t.TempDir()
	projects, projid := filepath.Join(dir, "projects"), filepath.Join(dir, "projid")
	if err := os.WriteFile(projects, []byte("9:/data/vol\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(projid, []byte("vol:9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if report, err := GetExt4Limits("/data", projects, projid); err != nil || report.ByPath["/data/vol"] != 102400 {
		t.Errorf("GetExt4Limits = %+v, %v", report, err)
	}
	for _, read := range []func(string, string, string) (map[string]uint64, map[string]uint64, error){
		GetExt4QuotaReport, GetExt4QuotaReportStrict, GetExt4QuotaReportChecked,
	} {
		limits, _, err := read("/data", projects, projid)
		if err != nil || limits["/data/vol"] != 102400 {
			t.Errorf("report = %v, %v", limits, err)
		}
	}
	for _, call := range r.calls {
		if got := call.name + " " + strings.Join(call.args, " "); got != "repquota -P /data" {
			t.Errorf("argv = %q", got)
		}
	}
	if len(r.calls) != 4 {
		t.Errorf("calls = %d", len(r.calls))
	}
}

func TestCheckedReadBacksFailOnToolErrors(t *testing.T) {
	const extDenied = "repquota: Cannot get quota for project 9 from kernel on /dev/loop0: Operation not permitted\n"
	restore := SetCommandRunnerForTesting(outputRunner(extDenied))
	defer restore()
	var toolErr *ToolError
	if _, _, err := GetExt4ProjectHardLimit("/data", "9"); !errors.As(err, &toolErr) {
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
