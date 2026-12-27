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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// A .pending whose retiring is not durable yet comes back after a power loss,
// and its restore would drop a line added in between.
func TestAddSyncsTheStateDirectoryFirst(t *testing.T) {
	for name, c := range map[string]struct {
		projects, projid string
		syncs            int
	}{
		"new project":        {"1:/a\n2:/b\n", "pv_a:1\npv_b:2\n", 1},
		"path line missing":  {"1:/a\n2:/b\n", "pv_a:1\npv_b:2\npv_c:3\n", 1},
		"name line missing":  {"1:/a\n2:/b\n3:/c\n", "pv_a:1\npv_b:2\n", 1},
		"nothing to be done": {"1:/a\n2:/b\n3:/c\n", "pv_a:1\npv_b:2\npv_c:3\n", 0},
	} {
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, c.projects, c.projid)
			state := t.TempDir()
			var seen []string
			onRenameSync(t, func(dir string) error {
				seen = append(seen, dir+"|"+readFile(t, projects)+"|"+readFile(t, projid))
				return nil
			})
			if err := AddProject("/c", "pv_c", 3, projects, projid, state); err != nil {
				t.Fatal(err)
			}
			want := slices.Repeat([]string{state + "|" + c.projects + "|" + c.projid}, c.syncs)
			if !slices.Equal(seen, want) {
				t.Errorf("synced %q, want %q", seen, want)
			}
		})
	}
}

// There is no evidence of a .pending, so a failed sync stops nothing.
func TestAddGoesOnWhenTheSyncFails(t *testing.T) {
	projects, projid := mappingFiles(t, goodProjects, goodProjid)
	onRenameSync(t, func(string) error { return syscall.EIO })
	log := captureLog(t)
	if err := AddProject("/c", "pv_c", 3, projects, projid, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, projects); got != goodProjects+"3:/c\n" {
		t.Errorf("projects = %q", got)
	}
	if out := log.String(); strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, "input/output error") {
		t.Errorf("log = %q", out)
	}
}

// Without a state directory there is nothing to sync, and nothing to report.
func TestAddSyncsNoMissingStateDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	parent := t.TempDir()
	if err := os.Chmod(parent, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(parent, 0o755) })
	file := filepath.Join(t.TempDir(), "file")
	writeString(t, file, "")
	for name, state := range map[string]string{
		"empty": "", "cannot be created": filepath.Join(parent, "state"), "under a file": filepath.Join(file, "state"),
	} {
		t.Run(name, func(t *testing.T) {
			warnUnlockedOnce = sync.Once{}
			projects, projid := mappingFiles(t, "", "")
			log := captureLog(t)
			if err := AddProject("/c", "pv_c", 3, projects, projid, state); err != nil {
				t.Fatal(err)
			}
			if out := log.String(); strings.Contains(out, "sync") {
				t.Errorf("log = %q", out)
			}
			if _, err := os.Stat(filepath.Join(parent, "state")); !os.IsNotExist(err) {
				t.Errorf("state directory: %v", err)
			}
		})
	}
}

var unsyncable = []syscall.Errno{syscall.EINVAL, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS}

// A file system without directory fsync must not block writes or the start.
func TestStateDirectoryThatCannotBeSynced(t *testing.T) {
	for _, errno := range unsyncable {
		t.Run(errno.Error(), func(t *testing.T) {
			onRenameSync(t, func(dir string) error { return &os.PathError{Op: "sync", Path: dir, Err: errno} })
			log := captureLog(t)
			target, state := backupFixture(t, "", goodProjects, "-")
			recoverFile(t, target, state)
			wantState(t, target, state, goodProjects, "-", goodProjects)
			_, projid := mappingFiles(t, "", goodProjid)
			if err := AddProject("/c", "pv_c", 3, target, projid, state); err != nil {
				t.Fatal(err)
			}
			if err := removeLineFromFile(target, "1:", state); err != nil {
				t.Fatal(err)
			}
			wantState(t, target, state, "2:/b\n3:/c\n", "-", goodProjects+"3:/c\n")
			// Taking over an earlier release's backup syncs too.
			target, state = earlier(t, "", goodProjects, "-")
			recoverFile(t, target, state)
			wantState(t, target, state, goodProjects, "-", goodProjects)
			if strings.Contains(log.String(), "power loss may bring") {
				t.Errorf("log = %q", log)
			}
		})
	}
}

// Every other name is taken, so nothing is overwritten and the .bak stays.
func TestEarlierBackupIsSetAsideUnderAFreeName(t *testing.T) {
	const bak = goodProjects + manual
	for name, c := range map[string]struct {
		taken int
		free  string
	}{
		"first":     {0, "projects.bak.old"},
		"third":     {2, "projects.bak.old.2"},
		"last":      {maxSetAside - 1, "projects.bak.old." + strconv.Itoa(maxSetAside-1)},
		"none left": {maxSetAside, "projects.bak"},
	} {
		t.Run(name, func(t *testing.T) {
			projects, state := earlier(t, "", "9:/older\n", bak)
			var taken []string
			for i := range c.taken {
				old := filepath.Join(state, "projects.bak.old")
				if i > 0 {
					old += "." + strconv.Itoa(i)
				}
				writeString(t, old, "taken "+old)
				taken = append(taken, old)
			}
			log := captureLog(t)
			recoverFile(t, projects, state)
			wantState(t, projects, state, bak, "-", bak)
			if got := readFile(t, filepath.Join(state, c.free)); got != "9:/older\n" {
				t.Errorf("%s = %q", c.free, got)
			}
			if c.free != "projects.bak" {
				wantNoBak(t, state)
			}
			for _, old := range taken {
				if got := readFile(t, old); got != "taken "+old {
					t.Errorf("%s = %q", old, got)
				}
			}
			if out := log.String(); !strings.Contains(out, "level=WARN") {
				t.Errorf("log = %q", out)
			}
		})
	}
}

// It may hold a .pending, so nothing is written and the agent does not start.
func TestUnsearchableStateDirectoryRefusesWrites(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	for writer, w := range mappingWriters {
		t.Run(writer, func(t *testing.T) {
			projects, projid := mappingFiles(t, goodProjects, goodProjid)
			state := t.TempDir()
			if err := os.Chmod(state, 0o666); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(state, 0o755) })
			if err := w.write(projects, projid, state); !errors.Is(err, ErrRestoreFailed) {
				t.Errorf("err = %v, want ErrRestoreFailed", err)
			}
			if err := RecoverProjectFile(projects, state); !errors.Is(err, ErrRestoreFailed) {
				t.Errorf("start: err = %v, want ErrRestoreFailed", err)
			}
			if p, i := readFile(t, projects), readFile(t, projid); p != goodProjects || i != goodProjid {
				t.Errorf("projects = %q projid = %q, want them unchanged", p, i)
			}
		})
	}
}

// A state directory that can be searched but not written holds no surprise.
func TestReadOnlyStateDirectoryStillWrites(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	for name, lockFile := range map[string]bool{"without a lock file": false, "with a lock file": true} {
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, "", "")
			state := t.TempDir()
			if lockFile {
				writeString(t, filepath.Join(state, mappingLockName), "")
			}
			if err := os.Chmod(state, 0o555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(state, 0o755) })
			recoverFile(t, projects, state)
			if err := AddProject("/c", "pv_c", 3, projects, projid, state); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, projects); got != "3:/c\n" {
				t.Errorf("projects = %q", got)
			}
		})
	}
}

// The backup's own write syncs the state directory too; the mapping files'
// directory keeps failing the write.
func TestOnlyTheStateDirectoryMayBeUnsyncable(t *testing.T) {
	for _, errno := range unsyncable {
		t.Run(errno.Error(), func(t *testing.T) {
			warnUnsyncableOnce = sync.Once{}
			target, state := backupFixture(t, goodProjects, "-", "-")
			prev := dirSyncFaultForTest
			t.Cleanup(func() { dirSyncFaultForTest = prev })
			faulty := state
			dirSyncFaultForTest = func(dir string) error {
				if dir == faulty {
					return &os.PathError{Op: "sync", Path: dir, Err: errno}
				}
				return nil
			}
			log := captureLog(t)
			if err := removeLineFromFile(target, "1:", state); err != nil {
				t.Fatal(err)
			}
			wantState(t, target, state, "2:/b\n", "-", goodProjects)
			if out := log.String(); strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, "cannot be synced") {
				t.Errorf("log = %q", out)
			}
			faulty = filepath.Dir(target)
			_, projid := mappingFiles(t, "", goodProjid)
			if err := AddProject("/c", "pv_c", 3, target, projid, state); !errors.Is(err, errno) {
				t.Errorf("mapping directory: err = %v, want %v", err, errno)
			}
			if err := removeLineFromFile(target, "2:", state); !errors.Is(err, errno) {
				t.Errorf("mapping directory rewrite: err = %v, want %v", err, errno)
			}
		})
	}
}
