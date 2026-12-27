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
	"syscall"
	"testing"
)

// onBackupWrite runs f before each write of a backup; its error replaces the write.
func onBackupWrite(t *testing.T, f func(path string) error) {
	t.Helper()
	prev := backupWriteFaultForTest
	t.Cleanup(func() { backupWriteFaultForTest = prev })
	backupWriteFaultForTest = f
}

// crashMidRewrite removes a line and dies between the backup and the rewrite.
func crashMidRewrite(t *testing.T, target, state string) {
	t.Helper()
	duringRewrite(t, func() { panic("crash") })
	defer func() { _ = recover() }()
	_ = removeLineFromFile(target, "1:", state)
}

func wantNoTmp(t *testing.T, state string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(state, "projects.bak.tmp")); !os.IsNotExist(err) {
		t.Errorf("temporary file left: %v", err)
	}
}

// On a full disk the previous copy holds the space the new backup needs.
func TestFullDiskGivesUpThePreviousCopy(t *testing.T) {
	const old = "1:/a\n2:/b\n"
	for name, c := range map[string]struct {
		err       error
		stillFull bool
		bak, prev string
		writes    int
	}{
		"no space":              {syscall.ENOSPC, false, old, "-", 2},
		"over disk quota":       {syscall.EDQUOT, false, old, "-", 2},
		"still no space":        {syscall.ENOSPC, true, "-", "-", 2},
		"another error instead": {syscall.EIO, true, "-", "0:/older\n", 1},
	} {
		t.Run(name, func(t *testing.T) {
			target, state := backupFixture(t, old, "-", "0:/older\n")
			prev := filepath.Join(state, "projects.prev")
			writes := 0
			onBackupWrite(t, func(path string) error {
				writes++
				if _, err := os.Stat(prev); err == nil || c.stillFull {
					writeString(t, path, "1:/a\n2")
					return &os.PathError{Op: "write", Path: path, Err: c.err}
				}
				return nil
			})
			log := captureLog(t)
			crashMidRewrite(t, target, state)
			wantState(t, target, state, old, c.bak, c.prev)
			wantNoTmp(t, state)
			if writes != c.writes {
				t.Errorf("%d writes, want %d", writes, c.writes)
			}
			if c.bak == "-" && !strings.Contains(log.String(), "proceeding without one") {
				t.Errorf("log = %q", log)
			}
		})
	}
}

func TestPartialBackupNeverPassesForOne(t *testing.T) {
	const old = "1:/a\n2:/b\n"
	t.Run("crash while writing it", func(t *testing.T) {
		target, state := backupFixture(t, old, "-", "0:/older\n")
		onBackupWrite(t, func(path string) error {
			writeString(t, path, "1:/a\n2")
			panic("crash")
		})
		func() {
			defer func() { _ = recover() }()
			_ = removeLineFromFile(target, "1:", state)
		}()
		recoverFile(t, target, state)
		wantState(t, target, state, old, "-", "0:/older\n")
	})
	t.Run("failed write keeps the existing copy", func(t *testing.T) {
		target, state := backupFixture(t, old, "9:/kept\n", "-")
		onBackupWrite(t, func(path string) error {
			writeString(t, path, "1:/a\n2")
			return syscall.EIO
		})
		crashMidRewrite(t, target, state)
		wantState(t, target, state, old, "9:/kept\n", "-")
		wantNoTmp(t, state)
	})
}

const (
	goodProjects = "1:/a\n2:/b\n"
	goodProjid   = "pv_a:1\npv_b:2\n"
)

var mappingWriters = map[string]struct {
	write            func(projects, projid, state string) error
	projects, projid string // after writing to the good files
}{
	"add": {
		func(p, i, s string) error { return AddProject("/c", "pv_c", 3, p, i, s) },
		goodProjects + "3:/c\n", goodProjid + "pv_c:3\n",
	},
	"remove": {
		func(p, i, s string) error {
			id, name, err := RemoveProjectByPath("/a", p, i, s)
			if err == nil && (id != "1" || name != "pv_a") {
				return errors.New("removed " + id + " " + name)
			}
			return err
		},
		"2:/b\n", "pv_b:2\n",
	},
	"retire": {
		func(p, i, s string) error {
			return RetireProjects(ProjectClaim{IDs: []string{"1"}, Names: []string{"pv_a"}, Paths: []string{"/a"}}, p, i, s)
		},
		"2:/b\n", "pv_b:2\n",
	},
}

// killedWriter is what a writer killed mid-rewrite leaves of the named file.
func killedWriter(t *testing.T, name, left string) (projects, projid, state string) {
	t.Helper()
	projects, projid = mappingFiles(t, goodProjects, goodProjid)
	state = t.TempDir()
	damaged := map[string]string{"projects": projects, "projid": projid}[name]
	writeString(t, filepath.Join(state, name+".bak"), readFile(t, damaged))
	writeString(t, damaged, left)
	return projects, projid, state
}

// The agent keeps running after another writer was killed: its next write must
// restore first, not bury the damage or overwrite the good backup.
func TestEveryWriterRecoversFirst(t *testing.T) {
	for writer, w := range mappingWriters {
		for _, file := range []string{"projects", "projid"} {
			for shape, left := range map[string]string{"truncated": "", "torn": "torn"} {
				t.Run(writer+" "+file+" "+shape, func(t *testing.T) {
					projects, projid, state := killedWriter(t, file, left)
					if err := w.write(projects, projid, state); err != nil {
						t.Fatal(err)
					}
					if p, i := readFile(t, projects), readFile(t, projid); p != w.projects || i != w.projid {
						t.Errorf("projects = %q projid = %q, want %q %q", p, i, w.projects, w.projid)
					}
					if _, err := os.Stat(filepath.Join(state, file+".bak")); !os.IsNotExist(err) {
						t.Errorf("backup not retired: %v", err)
					}
				})
			}
		}
	}
}

func TestWriterFailsWhenTheRestoreFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	for writer, w := range mappingWriters {
		t.Run(writer, func(t *testing.T) {
			projects, projid, state := killedWriter(t, "projid", "")
			if err := os.Chmod(projid, 0o444); err != nil {
				t.Fatal(err)
			}
			if err := w.write(projects, projid, state); !errors.Is(err, ErrRestoreFailed) {
				t.Errorf("err = %v, want ErrRestoreFailed", err)
			}
			if p, i := readFile(t, projects), readFile(t, projid); p != goodProjects || i != "" {
				t.Errorf("projects = %q projid = %q, want nothing written", p, i)
			}
			if got := readFile(t, filepath.Join(state, "projid.bak")); got != goodProjid {
				t.Errorf("backup = %q", got)
			}
		})
	}
}

// Damage without a backup is for the start to report, not every write.
func TestWritersDoNotReportDamageWithoutBackup(t *testing.T) {
	projects, projid := mappingFiles(t, "stray\n", "")
	log := captureLog(t)
	if err := AddProject("/c", "pv_c", 3, projects, projid, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "level=ERROR") {
		t.Errorf("log = %q", log)
	}
}

// The rewrite may have been cut at a line boundary.
func TestRetiringAFoundBackupWarns(t *testing.T) {
	target, state := backupFixture(t, "2:/b\n", "1:/a\n2:/b\n", "-")
	log := captureLog(t)
	recoverFile(t, target, state)
	for _, want := range []string{"level=WARN", "file=" + target, filepath.Join(state, "projects.prev")} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("log lacks %q: %s", want, log)
		}
	}
}

func TestRecoverWithAnUnreadableBackup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	for name, c := range map[string]struct {
		content string
		fails   bool
	}{
		"damaged":     {"stray\n", true},
		"empty":       {"", true},
		"well formed": {"1:/a\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			target, state := backupFixture(t, c.content, "1:/a\n", "-")
			if err := os.Chmod(filepath.Join(state, "projects.bak"), 0); err != nil {
				t.Fatal(err)
			}
			log := captureLog(t)
			err := RecoverProjectFile(target, state)
			if errors.Is(err, ErrRestoreFailed) != c.fails || errors.Is(err, os.ErrPermission) != c.fails {
				t.Errorf("err = %v, fails want %v", err, c.fails)
			}
			if strings.Contains(log.String(), "no backup") {
				t.Errorf("log = %q", log)
			}
		})
	}
}

// An unusable state directory holds no backup: empty files stay writable (D3).
func TestUnusableStateDirectoryStillWrites(t *testing.T) {
	projects, projid := mappingFiles(t, "", "")
	state := filepath.Join(t.TempDir(), "not-a-directory")
	writeString(t, state, "")
	if err := AddProject("/c", "pv_c", 3, projects, projid, state); err != nil {
		t.Fatal(err)
	}
}

// A backup that cannot be opened for lack of descriptors may be there next time.
func TestRecoverOutOfFilesReadingTheBackup(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.EMFILE, syscall.ENFILE} {
		t.Run(errno.Error(), func(t *testing.T) {
			target, state := backupFixture(t, "1:/a\n", "1:/a\n2:/b\n", "-")
			prev := backupReadFaultForTest
			t.Cleanup(func() { backupReadFaultForTest = prev })
			backupReadFaultForTest = func(path string) error {
				return &os.PathError{Op: "open", Path: path, Err: errno}
			}
			if err := RecoverProjectFile(target, state); !errors.Is(err, errno) {
				t.Errorf("err = %v, want %v", err, errno)
			}
			wantState(t, target, state, "1:/a\n", "1:/a\n2:/b\n", "-")
		})
	}
}

// Both renames of the backup are made durable.
func TestBackupRenamesAreSynced(t *testing.T) {
	target, state := backupFixture(t, "1:/a\n2:/b\n", "-", "-")
	var seen []string
	prev := renameSyncForTest
	t.Cleanup(func() { renameSyncForTest = prev })
	renameSyncForTest = func(dir string) {
		names, err := filepath.Glob(filepath.Join(dir, "projects.*"))
		if err != nil {
			t.Error(err)
		}
		for _, n := range names {
			seen = append(seen, filepath.Base(n))
		}
		seen = append(seen, readFile(t, target))
	}
	if err := removeLineFromFile(target, "1:", state); err != nil {
		t.Fatal(err)
	}
	want := []string{"projects.bak", "1:/a\n2:/b\n", "projects.prev", "2:/b\n"}
	if !slices.Equal(seen, want) {
		t.Errorf("synced %q, want %q", seen, want)
	}
}

// Without a projid file there is no name line to remove, which is no error.
func TestRemoveProjectByPathWithoutProjid(t *testing.T) {
	projects, _ := mappingFiles(t, "1:/a\n", "")
	id, name, err := RemoveProjectByPath("/a", projects, filepath.Join(t.TempDir(), "projid"), t.TempDir())
	if id != "1" || name != "" || err != nil {
		t.Errorf("id %q name %q err %v", id, name, err)
	}
	if got := readFile(t, projects); got != "" {
		t.Errorf("projects = %q", got)
	}
}
