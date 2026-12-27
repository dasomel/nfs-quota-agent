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

func mappingFiles(t *testing.T, projects, projid string) (string, string) {
	t.Helper()
	dir := t.TempDir()
	p, i := filepath.Join(dir, "projects"), filepath.Join(dir, "projid")
	for path, content := range map[string]string{p: projects, i: projid} {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return p, i
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestRetireProjects(t *testing.T) {
	for name, tc := range map[string]struct {
		projects, projid         string
		path, name               string
		id                       uint32
		wantProjects, wantProjid string
		wantPaths, wantNames     []string
	}{
		"path held by another id": {
			"12:/d/a\n123:/d/b\n", "pv_a:12\npv_a_b:123\n", "/d/a", "pv_new", 7,
			"123:/d/b\n", "pv_a_b:123\n", []string{"/d/a"}, []string{"pv_a"},
		},
		"own name and id at another path": {
			"7:/d/old\n77:/d/b\n", "pv_a:7\npv_ab:77\n", "/d/new", "pv_a", 7,
			"77:/d/b\n", "pv_ab:77\n", []string{"/d/old"}, []string{"pv_a"},
		},
		"the same line twice": {
			"12:/d/a\n12:/d/a\n", "pv_a:12\npv_a:12\n", "/d/a", "pv_new", 7,
			"", "", []string{"/d/a"}, []string{"pv_a"},
		},
		"our id held by another name": {
			"", "other:7\n", "/d/a", "pv_a", 7,
			"", "", nil, []string{"other"},
		},
		"our name held by another id": {
			"", "pv_a:99\n", "/d/a", "pv_a", 7,
			"", "", nil, []string{"pv_a"},
		},
		"both conflicts at once": {
			"# keep\n12:/d/new\n7:/d/old\n", "pv_a:7\npv_b:12\n", "/d/new", "pv_a", 7,
			"# keep\n", "", []string{"/d/new", "/d/old"}, []string{"pv_a", "pv_b"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, tc.projects, tc.projid)
			if tc.projects == "" {
				if err := os.Remove(projects); err != nil {
					t.Fatal(err)
				}
			}
			claim, err := ConflictingProjects(tc.path, tc.name, tc.id, projects, projid)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(claim.Paths)
			slices.Sort(claim.Names)
			if !slices.Equal(claim.Paths, tc.wantPaths) || !slices.Equal(claim.Names, tc.wantNames) {
				t.Errorf("claim = %+v", claim)
			}
			if err := RetireProjects(claim, projects, projid, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			if tc.projects != "" && readFile(t, projects) != tc.wantProjects {
				t.Errorf("projects = %q", readFile(t, projects))
			}
			if got := readFile(t, projid); got != tc.wantProjid {
				t.Errorf("projid = %q, want %q", got, tc.wantProjid)
			}
			if err := AddProject(tc.path, tc.name, tc.id, projects, projid, t.TempDir()); err != nil {
				t.Errorf("still conflicting: %v", err)
			}
		})
	}
}

func TestConflictingProjects_Uninterpretable(t *testing.T) {
	for name, tc := range map[string][2]string{
		"no conflicting line":       {"12:/d/b\n", "pv_b:12\n"},
		"indented line":             {"  12:/d/a\n", "pv_b:12\n"},
		"indented name line":        {"12:/d/a\n", "  pv_b:12\n"},
		"id is not a number":        {"x:/d/a\n", "pv_b:x\n"},
		"id zero":                   {"0:/d/a\n", "pv_b:0\n"},
		"empty path":                {"7:\n", "pv_a:7\n"},
		"bare name marker":          {"12:/d/a\n", "pv_a\npv_b:12\n"},
		"bare id marker":            {"12:/d/a\n7\n", "pv_b:12\n"},
		"stale name on a second id": {"12:/d/a\n", "pv_b:12\npv_b:99\n"},
		"empty name":                {"12:/d/a\n", ":12\n"},
	} {
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, tc[0], tc[1])
			if claim, err := ConflictingProjects("/d/a", "pv_a", 7, projects, projid); err == nil {
				t.Errorf("claim = %+v, want an error", claim)
			}
		})
	}
}

// The path line goes first: interrupted there, only a name line is left, which
// blocks nothing. The other order would leave a path line without a name,
// which cannot be told from an administrator's.
func TestRetireProjects_Order(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the file mode that interrupts the rewrite")
	}
	projects, projid := mappingFiles(t, "12:/d/a\n", "pv_a:12\n")
	if err := os.Chmod(projid, 0o444); err != nil {
		t.Fatal(err)
	}
	claim, err := ConflictingProjects("/d/a", "pv_new", 7, projects, projid)
	if err != nil {
		t.Fatal(err)
	}
	if err := RetireProjects(claim, projects, projid, t.TempDir()); err == nil {
		t.Fatal("want the interrupted rewrite reported")
	}
	if readFile(t, projects) != "" || readFile(t, projid) != "pv_a:12\n" {
		t.Errorf("projects = %q projid = %q", readFile(t, projects), readFile(t, projid))
	}
	if err := os.Chmod(projid, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := AddProject("/d/a", "pv_new", 7, projects, projid, t.TempDir()); err != nil {
		t.Errorf("the retry is still blocked: %v", err)
	}
}

// The files are shared with administrators: an ID with more than one path or
// name, or with none, may be theirs.
func TestConflictingProjects_Shared(t *testing.T) {
	for name, tc := range map[string]struct{ projects, projid, rule string }{
		"two paths": {"12:/d/a\n12:/srv/admin\n", "pv_a:12\n", "more than one path"},
		"two names": {"12:/d/a\n", "pv_a:12\npv_admin:12\n", "more than one name"},
		"no name":   {"12:/d/a\n", "pv_b:13\n", "no name"},
	} {
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, tc.projects, tc.projid)
			_, err := ConflictingProjects("/d/a", "pv_new", 7, projects, projid)
			if err == nil || !strings.Contains(err.Error(), tc.rule) {
				t.Errorf("err = %v, want the rule %q", err, tc.rule)
			}
		})
	}
}

// Real `repquota -P` output, banners included, through the limit reader.
func TestGetExt4Limits_ArgvAndBanners(t *testing.T) {
	projects, projid := mappingFiles(t, "", "")
	r := &fakeRunner{fn: func(string, ...string) ([]byte, error) {
		return []byte("*** Report for project quotas on device /dev/loop3\n" +
			"Block grace time: 7days; Inode grace time: 7days\n" +
			"                        Block limits                File limits\n" +
			"Project         used    soft    hard  grace    used  soft  hard  grace\n" +
			"----------------------------------------------------------------------\n" +
			"#0        --      20       0       0              2     0     0       \n"), nil
	}}
	withFakeRunner(t, r)
	report, err := GetExt4Limits("/data", projects, projid)
	if err != nil || report.Hidden || len(report.ByPath) != 0 {
		t.Errorf("banners alone = %+v, %v", report, err)
	}
	if len(r.calls) != 1 || r.calls[0].name != "repquota" || !slices.Equal(r.calls[0].args, []string{"-P", "/data"}) {
		t.Errorf("calls = %+v", r.calls)
	}
}

// A missing final newline is completed, not appended to.
func TestAppendToFile_NoFinalNewline(t *testing.T) {
	for before, want := range map[string]string{"": "b:2\n", "a:1": "a:1\nb:2\n", "a:1\n": "a:1\nb:2\n"} {
		path, _ := mappingFiles(t, before, "")
		if err := appendToFile(path, "b:2\n", "b", ""); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, path); got != want {
			t.Errorf("%q: got %q, want %q", before, got, want)
		}
	}
}

// Removal and crash recovery cope with a file without a final newline.
func TestRemoveLineFromFile_NoFinalNewline(t *testing.T) {
	path, _ := mappingFiles(t, "a:1\nb:2", "")
	state := t.TempDir()
	if err := removeLineFromFile(path, "b:", state); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "a:1" {
		t.Errorf("got %q", got)
	}
	// An interrupted rewrite of the same content.
	writeString(t, sidecarPath(path, state), "a:1\nb:2")
	writeString(t, path, "")
	if err := RecoverProjectFile(path, state); err != nil {
		t.Fatal(err)
	}
	if err := appendToFile(path, "c:3\n", "c", ""); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "a:1\nb:2\nc:3\n" {
		t.Errorf("after recovery and append: %q", got)
	}
}

// The limit is on the ID before the directory moves to it: a failure in
// between leaves an unused limit, never a directory without one.
func TestApply_LimitBeforeBinding(t *testing.T) {
	for name, apply := range map[string]func(string, string, string) error{
		"xfs": func(dir, projects, projid string) error {
			return ApplyXFSQuota("/data", dir, "p", 7, 1<<20, projects, projid, t.TempDir())
		},
		"ext4": func(dir, projects, projid string) error {
			return ApplyExt4Quota("/data", dir, "p", 7, 1<<20, projects, projid, t.TempDir())
		},
	} {
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, "", "")
			var steps []string
			fail := false
			r := &fakeRunner{fn: func(command string, args ...string) ([]byte, error) {
				step := "bind"
				if command == "setquota" || strings.Contains(strings.Join(args, " "), "limit -p") {
					step = "limit"
				}
				steps = append(steps, step)
				if fail && step == "limit" {
					return nil, errors.New("exit status 1")
				}
				return nil, nil
			}}
			withFakeRunner(t, r)
			if err := apply(t.TempDir(), projects, projid); err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(steps, []string{"limit", "bind"}) {
				t.Errorf("steps = %v", steps)
			}
			steps, fail = nil, true
			projects, projid = mappingFiles(t, "", "")
			if err := apply(t.TempDir(), projects, projid); err == nil || slices.Contains(steps, "bind") {
				t.Errorf("err = %v steps = %v: bound without a limit", err, steps)
			}
		})
	}
}
