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
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestLockHelper is the second process of the tests below.
func TestLockHelper(t *testing.T) {
	mode := os.Getenv("NFSQA_LOCK_HELPER")
	if mode == "" {
		return
	}
	projects, projid, state := os.Getenv("NFSQA_PROJECTS"), os.Getenv("NFSQA_PROJID"), os.Getenv("NFSQA_STATE")
	switch mode {
	case "add-one":
		reported := false
		mappingLockBusyForTest = func() {
			if !reported {
				reported = true
				fmt.Println("waiting")
			}
		}
		if err := AddProject("/d/live", "pv_live", 99, projects, projid, state); err != nil {
			t.Fatal(err)
		}
		fmt.Println("done")
	case "add-many":
		fmt.Println("started")
		for i := 100; i < 100+manyProjects; i++ {
			if err := AddProject(fmt.Sprintf("/d/new%d", i), fmt.Sprintf("pv_new%d", i), uint32(i), projects, projid, state); err != nil {
				t.Fatal(err)
			}
		}
	case "hold":
		if _, err := lockMappings(state); err != nil {
			t.Fatal(err)
		}
		fmt.Println("held")
		_, _ = io.Copy(io.Discard, os.Stdin)
	}
	os.Exit(0)
}

const manyProjects = 60

// startHelper runs TestLockHelper and returns the lines it prints.
func startHelper(t *testing.T, mode, projects, projid, state string) (*exec.Cmd, func() string) {
	t.Helper()
	// #nosec G204 G702 -- re-runs this test binary
	cmd := exec.Command(os.Args[0], "-test.run=^TestLockHelper$")
	cmd.Env = append(os.Environ(), "NFSQA_LOCK_HELPER="+mode, "NFSQA_PROJECTS="+projects, "NFSQA_PROJID="+projid, "NFSQA_STATE="+state)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	lines := bufio.NewScanner(stdout)
	return cmd, func() string {
		if !lines.Scan() {
			t.Fatalf("helper %s ended early: %v", mode, lines.Err())
		}
		return lines.Text()
	}
}

// duringRewrite calls f between the next removal's read and its rewrite.
func duringRewrite(t *testing.T, f func()) {
	t.Helper()
	prev := beforeRewriteForTest
	t.Cleanup(func() { beforeRewriteForTest = prev })
	beforeRewriteForTest = func() {
		beforeRewriteForTest = prev
		f()
	}
}

// Another process appends while a removal has read the file but not yet
// rewritten it. Without the lock its line is lost.
func TestAppendDuringRemovalIsKept(t *testing.T) {
	for name, remove := range map[string]func(projects, projid, state string) error{
		"RemoveProjectByPath": func(projects, projid, state string) error {
			_, _, err := RemoveProjectByPath("/d/gone", projects, projid, state)
			return err
		},
		"RetireProjects": func(projects, projid, state string) error {
			claim := ProjectClaim{IDs: []string{"12"}, Names: []string{"pv_gone"}, Paths: []string{"/d/gone"}}
			return RetireProjects(claim, projects, projid, state)
		},
	} {
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, "12:/d/gone\n", "pv_gone:12\n")
			state := t.TempDir()
			var next func() string
			duringRewrite(t, func() {
				_, next = startHelper(t, "add-one", projects, projid, state)
				// "waiting": the lock holds it off. "done": it wrote already.
				next()
			})
			if err := remove(projects, projid, state); err != nil {
				t.Fatal(err)
			}
			if got := next(); got != "done" {
				t.Fatalf("helper said %q", got)
			}
			if got := readFile(t, projects); got != "99:/d/live\n" {
				t.Errorf("projects = %q", got)
			}
			if got := readFile(t, projid); !strings.Contains(got, "pv_live:99\n") {
				t.Errorf("projid = %q", got)
			}
		})
	}
}

func TestTwoProcessesAddAndRemove(t *testing.T) {
	var projectLines, projidLines strings.Builder
	for i := 1; i <= manyProjects; i++ {
		fmt.Fprintf(&projectLines, "%d:/d/old%d\n", i, i)
		fmt.Fprintf(&projidLines, "pv_old%d:%d\n", i, i)
	}
	projects, projid := mappingFiles(t, projectLines.String(), projidLines.String())
	state := t.TempDir()

	cmd, next := startHelper(t, "add-many", projects, projid, state)
	next()
	for i := 1; i <= manyProjects; i++ {
		claim := ProjectClaim{IDs: []string{fmt.Sprint(i)}, Names: []string{fmt.Sprintf("pv_old%d", i)}, Paths: []string{fmt.Sprintf("/d/old%d", i)}}
		if err := RetireProjects(claim, projects, projid, state); err != nil {
			t.Fatal(err)
		}
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}

	gotProjects, err := ReadProjectsFile(projects)
	if err != nil {
		t.Fatal(err)
	}
	gotProjid, err := ReadProjidFile(projid)
	if err != nil {
		t.Fatal(err)
	}
	for i := 100; i < 100+manyProjects; i++ {
		id := fmt.Sprint(i)
		if gotProjects[id] != "/d/new"+id || gotProjid[id] != "pv_new"+id {
			t.Errorf("added project %s: path %q name %q", id, gotProjects[id], gotProjid[id])
		}
	}
	if len(gotProjects) != manyProjects || len(gotProjid) != manyProjects {
		t.Errorf("%d paths and %d names left, want %d of each", len(gotProjects), len(gotProjid), manyProjects)
	}
	for _, file := range []string{projects, projid} {
		if !WellFormedProjectFile([]byte(readFile(t, file))) {
			t.Errorf("%s is not well formed:\n%s", file, readFile(t, file))
		}
	}
}

// Every public writer, against a lock held elsewhere.
func TestWritersGiveUpOnAHeldLock(t *testing.T) {
	claim := ProjectClaim{IDs: []string{"12"}, Names: []string{"pv_a"}, Paths: []string{"/d/a"}}
	for name, c := range map[string]struct {
		projects, projid string // an empty one is truncated, for recovery to restore
		write            func(projects, projid, state string) error
	}{
		"AddProject": {"12:/d/a\n", "pv_a:12\n", func(p, i, s string) error { return AddProject("/d/b", "pv_b", 13, p, i, s) }},
		"RemoveProjectByPath": {"12:/d/a\n", "pv_a:12\n", func(p, i, s string) error {
			_, _, err := RemoveProjectByPath("/d/a", p, i, s)
			return err
		}},
		"RetireProjects":   {"12:/d/a\n", "pv_a:12\n", func(p, i, s string) error { return RetireProjects(claim, p, i, s) }},
		"recover projects": {"", "pv_a:12\n", func(p, _, s string) error { return RecoverProjectFile(p, s) }},
		"recover projid":   {"12:/d/a\n", "", func(_, i, s string) error { return RecoverProjectFile(i, s) }},
	} {
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, c.projects, c.projid)
			state := t.TempDir()
			for _, f := range []string{projects, projid} {
				if err := os.WriteFile(sidecarPath(f, state), []byte("1:/from/backup\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(SetMappingLockTimeoutForTesting(50 * time.Millisecond))
			unlock, err := lockMappings(state)
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()

			if err := c.write(projects, projid, state); !errors.Is(err, ErrMappingFilesLocked) {
				t.Fatalf("err = %v, want ErrMappingFilesLocked", err)
			}
			if gotP, gotI := readFile(t, projects), readFile(t, projid); gotP != c.projects || gotI != c.projid {
				t.Errorf("projects = %q projid = %q, want them unchanged", gotP, gotI)
			}
		})
	}
}

func writeString(t *testing.T, path, content string) {
	t.Helper()
	// #nosec G703 -- test temp dir
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// Every writer in turn, and again after one that failed or panicked: a lock not
// released, or taken twice by one writer, would run into the timeout.
func TestLockIsReleasedOnEveryPath(t *testing.T) {
	t.Cleanup(SetMappingLockTimeoutForTesting(200 * time.Millisecond))
	projects, projid := mappingFiles(t, "", "")
	state := t.TempDir()
	add := func() {
		t.Helper()
		if err := AddProject("/d/a", "pv_a", 12, projects, projid, state); err != nil {
			t.Fatal(err)
		}
	}

	add()
	if err := AddProject("/d/a", "pv_other", 13, projects, projid, state); !errors.Is(err, ErrProjectConflict) {
		t.Fatalf("err = %v, want a conflict", err)
	}
	claim, err := ConflictingProjects("/d/a", "pv_other", 13, projects, projid)
	if err != nil {
		t.Fatal(err)
	}
	if err := RetireProjects(claim, projects, projid, state); err != nil {
		t.Fatal(err)
	}
	add()
	remove := func() error {
		_, _, err := RemoveProjectByPath("/d/a", projects, projid, state)
		return err
	}
	if err := remove(); err != nil {
		t.Fatal(err)
	}
	add()
	if os.Geteuid() != 0 { // root ignores the permission bits
		if err := os.Chmod(projects, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := remove(); !errors.Is(err, os.ErrPermission) {
			t.Fatalf("err = %v, want permission denied", err)
		}
		if err := os.Chmod(projects, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := RecoverProjectFile(projects, state); err != nil {
		t.Fatal(err)
	}
	if err := RecoverProjectFile(projid, state); err != nil {
		t.Fatal(err)
	}
	add()
	func() {
		defer func() {
			if recover() == nil {
				t.Error("no panic")
			}
		}()
		duringRewrite(t, func() { panic("boom") })
		_ = remove()
	}()
	add()
}

func TestKilledHolderDoesNotBlock(t *testing.T) {
	projects, projid := mappingFiles(t, "", "")
	state := t.TempDir()
	cmd, next := startHelper(t, "hold", projects, projid, state)
	next()
	t.Cleanup(SetMappingLockTimeoutForTesting(50 * time.Millisecond))
	if err := AddProject("/d/a", "pv_a", 12, projects, projid, state); !errors.Is(err, ErrMappingFilesLocked) {
		t.Fatalf("err = %v, want ErrMappingFilesLocked", err)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	if err := AddProject("/d/a", "pv_a", 12, projects, projid, state); err != nil {
		t.Fatal(err)
	}
}

func TestFlockErrors(t *testing.T) {
	prev := flockFile
	t.Cleanup(func() { flockFile = prev })
	for _, errno := range []syscall.Errno{syscall.ENOLCK, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS} {
		flockFile = func(int, int) error { return errno }
		projects, projid := mappingFiles(t, "", "")
		if err := AddProject("/d/a", "pv_a", 12, projects, projid, t.TempDir()); err != nil {
			t.Errorf("%v: %v, want the write to go on unlocked", errno, err)
		}
		if got := readFile(t, projects); got != "12:/d/a\n" {
			t.Errorf("%v: projects = %q", errno, got)
		}
	}

	flockFile = func(int, int) error { return syscall.EIO }
	projects, projid := mappingFiles(t, "", "")
	if err := AddProject("/d/a", "pv_a", 12, projects, projid, t.TempDir()); !errors.Is(err, syscall.EIO) {
		t.Errorf("err = %v, want EIO", err)
	}
	if got := readFile(t, projects) + readFile(t, projid); got != "" {
		t.Errorf("wrote %q although the lock failed", got)
	}
}

// The lock file is private to its owner, also one that was not.
func TestLockFileIsOwnerOnly(t *testing.T) {
	for name, existing := range map[string]os.FileMode{"created": 0, "tightened": 0o644} {
		t.Run(name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			lock := filepath.Join(state, mappingLockName)
			if existing != 0 {
				if err := os.Mkdir(state, 0o755); err != nil {
					t.Fatal(err)
				}
				writeString(t, lock, "")
				if err := os.Chmod(lock, existing); err != nil {
					t.Fatal(err)
				}
			}
			projects, projid := mappingFiles(t, "", "")
			if err := AddProject("/d/a", "pv_a", 12, projects, projid, state); err != nil {
				t.Fatal(err)
			}
			fi, err := os.Stat(lock)
			if err != nil {
				t.Fatal(err)
			}
			if got := fi.Mode().Perm(); got != 0o600 {
				t.Errorf("mode = %o, want 600", got)
			}
		})
	}
}

func TestLockFileSymlinkIsNotFollowed(t *testing.T) {
	state := t.TempDir()
	target := filepath.Join(t.TempDir(), "target")
	writeString(t, target, "")
	if err := os.Chmod(target, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(state, mappingLockName)); err != nil {
		t.Fatal(err)
	}
	if f, err := openLockFile(state); err == nil {
		_ = f.Close()
		t.Fatal("opened a symlinked lock file")
	}
	fi, err := os.Stat(target)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o644 {
		t.Errorf("target mode = %o, want it untouched", got)
	}
}

// Without a usable lock file the mapping files are written as before the lock.
func TestUnusableStateDirWritesUnlocked(t *testing.T) {
	notADir := filepath.Join(t.TempDir(), "file")
	writeString(t, notADir, "")
	symlinked := t.TempDir()
	if err := os.Symlink(notADir, filepath.Join(symlinked, mappingLockName)); err != nil {
		t.Fatal(err)
	}
	for name, state := range map[string]string{"empty": "", "under a file": filepath.Join(notADir, "state"), "symlinked lock": symlinked} {
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, "", "")
			if err := AddProject("/d/a", "pv_a", 12, projects, projid, state); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, projects); got != "12:/d/a\n" {
				t.Errorf("projects = %q", got)
			}
			if _, _, err := RemoveProjectByPath("/d/a", projects, projid, state); err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, projects) + readFile(t, projid); got != "" {
				t.Errorf("left %q", got)
			}
		})
	}
}

// The files changed after the claim was read: nothing is removed.
func TestRetireProjectsRefusesAChangedMapping(t *testing.T) {
	full := ProjectClaim{IDs: []string{"12"}, Names: []string{"pv_a"}, Paths: []string{"/d/a"}}
	nameOnly := ProjectClaim{IDs: []string{"12"}, Names: []string{"pv_a"}}
	for name, c := range map[string]struct {
		claim            ProjectClaim
		projects, projid string
	}{
		"id given another path":    {full, "12:/d/live\n", "pv_a:12\n"},
		"name line got its path":   {nameOnly, "12:/d/a\n", "pv_a:12\n"},
		"name moved to another id": {full, "12:/d/a\n", "pv_a:13\n"},
		"id given another name":    {full, "12:/d/a\n", "pv_b:12\n"},
	} {
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, c.projects, c.projid)
			if err := RetireProjects(c.claim, projects, projid, t.TempDir()); err == nil {
				t.Error("want a refusal")
			}
			if readFile(t, projects) != c.projects || readFile(t, projid) != c.projid {
				t.Errorf("projects = %q projid = %q", readFile(t, projects), readFile(t, projid))
			}
		})
	}
}

// A same-size rewrite by another process within one timestamp tick keeps the
// cache's stat key: AddProject must decide on what is on disk.
func TestAddProjectDoesNotTrustTheCache(t *testing.T) {
	ResetMappingCacheForTesting()
	t.Cleanup(ResetMappingCacheForTesting)
	projects, projid := mappingFiles(t, "12:/d/a\n", "pv_a:12\n")
	for _, f := range []string{projects, projid} {
		fi, err := os.Stat(f)
		if err != nil {
			t.Fatal(err)
		}
		sk, ok := getStatKey(fi)
		if !ok {
			t.Skip("no stat key, so no cache, on this platform")
		}
		mappingCache[f] = cachedMapping{stat: sk, colonMap: map[string]string{}, invertedMap: map[string]string{}}
	}
	if err := AddProject("/d/a", "pv_b", 13, projects, projid, t.TempDir()); !errors.Is(err, ErrProjectConflict) {
		t.Fatalf("err = %v, want a conflict", err)
	}
}

// The mapping files are world-readable and flock works on a read-only
// descriptor, so a lock on one of them would be any local user's to hold.
func TestHolderOfTheProjectsFileDoesNotBlockWriters(t *testing.T) {
	projects, projid := mappingFiles(t, "12:/d/a\n14:/d/c\n", "pv_a:12\npv_c:14\n")
	state := t.TempDir()
	holder, err := os.Open(projects)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close() }()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(SetMappingLockTimeoutForTesting(50 * time.Millisecond))

	if err := AddProject("/d/b", "pv_b", 13, projects, projid, state); err != nil {
		t.Errorf("AddProject: %v", err)
	}
	if _, _, err := RemoveProjectByPath("/d/a", projects, projid, state); err != nil {
		t.Errorf("RemoveProjectByPath: %v", err)
	}
	claim := ProjectClaim{IDs: []string{"14"}, Names: []string{"pv_c"}, Paths: []string{"/d/c"}}
	if err := RetireProjects(claim, projects, projid, state); err != nil {
		t.Errorf("RetireProjects: %v", err)
	}
}

// Running out of file descriptors passes; writing unlocked then would not.
func TestNoFileDescriptorsWritesNothing(t *testing.T) {
	projects, projid := mappingFiles(t, "", "")
	state := t.TempDir()
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	none := limit
	none.Cur = 0
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &none); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockMappings(state)
	if rerr := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); rerr != nil {
		t.Fatal(rerr)
	}
	if !errors.Is(err, syscall.EMFILE) {
		t.Errorf("lockMappings = %v, want EMFILE", err)
	}
	if err == nil {
		unlock()
	}
	if err := AddProject("/d/a", "pv_a", 12, projects, projid, state); err != nil {
		t.Errorf("AddProject once descriptors are back: %v", err)
	}
}
