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

// manual stands for an administrator's line, which only the backup can bring back.
const manual = "4242:/export/manual\n"

// cutRestores makes every restore stop after n bytes with a full disk, until
// the returned function ends that.
func cutRestores(t *testing.T, target, content string, n int) (end func()) {
	t.Helper()
	prev := restoreFaultForTest
	end = func() { restoreFaultForTest = prev }
	t.Cleanup(end)
	restoreFaultForTest = func() error {
		writeString(t, target, content[:n])
		return &os.PathError{Op: "write", Path: target, Err: syscall.ENOSPC}
	}
	return end
}

// interrupted leaves what a removal from projects, killed with left written, does.
func interrupted(t *testing.T, projects, state, left string) {
	t.Helper()
	duringRewrite(t, func() {
		writeString(t, projects, left)
		panic("crash")
	})
	defer func() { _ = recover() }()
	_ = removeLineFromFile(projects, "1:", state)
}

// retries are what may next find an unfinished rewrite, and what each makes of
// the restored files.
func retries() map[string]struct {
	write            func(projects, projid, state string) error
	projects, projid string
} {
	all := map[string]struct {
		write            func(projects, projid, state string) error
		projects, projid string
	}{
		"start": {
			func(p, _, s string) error { return RecoverProjectFile(p, s) },
			goodProjects + manual, goodProjid,
		},
	}
	for name, w := range mappingWriters {
		w.projects = map[string]string{
			"add":    goodProjects + manual + "3:/c\n",
			"remove": "2:/b\n" + manual,
			"retire": "2:/b\n" + manual,
		}[name]
		all[name] = w
	}
	return all
}

func TestCutRestoreIsRepeated(t *testing.T) {
	const content = goodProjects + manual
	for name, r := range retries() {
		t.Run(name, func(t *testing.T) {
			for n := 0; n <= len(content); n++ {
				projects, projid := mappingFiles(t, content, goodProjid)
				state := t.TempDir()
				interrupted(t, projects, state, "")
				end := cutRestores(t, projects, content, n)
				// Twice: the start, and the restart with the disk still full.
				for range 2 {
					if err := r.write(projects, projid, state); !errors.Is(err, ErrRestoreFailed) {
						t.Fatalf("cut at %d: err = %v, want ErrRestoreFailed", n, err)
					}
				}
				end()
				if err := r.write(projects, projid, state); err != nil {
					t.Fatalf("cut at %d: %v", n, err)
				}
				if p, i := readFile(t, projects), readFile(t, projid); p != r.projects || i != r.projid {
					t.Fatalf("cut at %d: projects = %q projid = %q, want %q %q", n, p, i, r.projects, r.projid)
				}
			}
		})
	}
}

func TestCutRewriteIsAlwaysRestored(t *testing.T) {
	const content, rewritten = goodProjects + manual, "2:/b\n" + manual
	for n := 0; n <= len(rewritten); n++ {
		projects, _ := mappingFiles(t, content, "")
		state := t.TempDir()
		interrupted(t, projects, state, rewritten[:n])
		recoverFile(t, projects, state)
		if got := readFile(t, projects); got != content {
			t.Fatalf("cut at %d: %q", n, got)
		}
		wantState(t, projects, state, content, "-", content)
	}
}

func addProjects(t *testing.T, projects, projid, state string, want error, names ...string) {
	t.Helper()
	for i, name := range names {
		err := AddProject("/"+name, "pv_"+name, uint32(10+i+len(name)), projects, projid, state)
		if !errors.Is(err, want) {
			t.Fatalf("add %s: %v, want %v", name, err, want)
		}
	}
}

// A backup that cannot be retired is restored again, so nothing may be added.
func TestStuckBackupRefusesWrites(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	for name, c := range map[string]struct {
		writer string
		mode   os.FileMode
	}{
		"remove":                        {"remove", 0o555},
		"retire":                        {"retire", 0o555},
		"remove, unsearchable stateDir": {"remove", 0},
		"retire, unsearchable stateDir": {"retire", 0},
	} {
		remove := mappingWriters[c.writer].write
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, goodProjects, goodProjid)
			state := t.TempDir()
			writeString(t, filepath.Join(state, mappingLockName), "")
			t.Cleanup(func() { _ = os.Chmod(state, 0o755) })
			duringRewrite(t, func() {
				if err := os.Chmod(state, c.mode); err != nil {
					t.Fatal(err)
				}
			})
			log := captureLog(t)
			// The path line is gone; the name stays while it can come back.
			if err := remove(projects, projid, state); !errors.Is(err, ErrRestoreFailed) {
				t.Fatalf("err = %v, want ErrRestoreFailed", err)
			}
			if p, i := readFile(t, projects), readFile(t, projid); p != "2:/b\n" || i != goodProjid {
				t.Fatalf("projects = %q projid = %q", p, i)
			}
			if !strings.Contains(log.String(), "next write or start") {
				t.Errorf("log = %q", log)
			}
			addProjects(t, projects, projid, state, ErrRestoreFailed, "c", "c")
			// A backup that cannot be read is not restored either.
			want := goodProjects
			if c.mode == 0 {
				want = "2:/b\n"
			}
			if p, i := readFile(t, projects), readFile(t, projid); p != want || i != goodProjid {
				t.Fatalf("projects = %q projid = %q", p, i)
			}
			if err := os.Chmod(state, 0o755); err != nil {
				t.Fatal(err)
			}
			addProjects(t, projects, projid, state, nil, "c", "dd")
			if got := readFile(t, projects); got != goodProjects+"11:/c\n13:/dd\n" {
				t.Errorf("projects = %q", got)
			}
		})
	}
}

// With .prev unusable the backup is removed, not left to be restored.
func TestPreviousCopyBlocked(t *testing.T) {
	projects, projid := mappingFiles(t, goodProjects, goodProjid)
	state := t.TempDir()
	writeString(t, filepath.Join(mkdir(t, state, "projects.prev"), "in-the-way"), "")
	log := captureLog(t)
	if err := removeLineFromFile(projects, "1:", state); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log.String(), "level=WARN") {
		t.Errorf("log = %q", log)
	}
	addProjects(t, projects, projid, state, nil, "c", "dd")
	if got := readFile(t, projects); got != "2:/b\n11:/c\n13:/dd\n" {
		t.Errorf("projects = %q", got)
	}
}

func TestDeletedMappingFileIsNotRecreated(t *testing.T) {
	projects, _ := mappingFiles(t, goodProjects, "")
	state := t.TempDir()
	interrupted(t, projects, state, "")
	if err := os.Remove(projects); err != nil {
		t.Fatal(err)
	}
	log := captureLog(t)
	recoverFile(t, projects, state)
	wantState(t, projects, state, "-", "-", goodProjects)
	if !strings.Contains(log.String(), "level=WARN") {
		t.Errorf("log = %q", log)
	}
}

// earlier puts an earlier release's .bak beside content.
func earlier(t *testing.T, content, bak, pending string) (projects, state string) {
	t.Helper()
	projects, state = backupFixture(t, content, pending, "-")
	writeString(t, filepath.Join(state, "projects.bak"), bak)
	return projects, state
}

func wantNoBak(t *testing.T, state string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(state, "projects.bak")); !os.IsNotExist(err) {
		t.Errorf(".bak: %v", err)
	}
}

func TestEarlierBackupAtStart(t *testing.T) {
	const bak = goodProjects + manual
	for name, content := range map[string]string{"empty": "", "malformed": "1:/a\nstray\n"} {
		t.Run(name, func(t *testing.T) {
			projects, state := earlier(t, content, bak, "-")
			recoverFile(t, projects, state)
			wantState(t, projects, state, bak, "-", bak)
			wantNoBak(t, state)
		})
		t.Run(name+", restore cut", func(t *testing.T) {
			for n := 0; n <= len(bak); n++ {
				projects, state := earlier(t, content, bak, "-")
				end := cutRestores(t, projects, bak, n)
				for range 2 {
					if err := RecoverProjectFile(projects, state); !errors.Is(err, ErrRestoreFailed) {
						t.Fatalf("cut at %d: %v", n, err)
					}
				}
				end()
				recoverFile(t, projects, state)
				wantState(t, projects, state, bak, "-", bak)
			}
		})
	}
	t.Run("well formed", func(t *testing.T) {
		projects, state := earlier(t, "2:/b\n", bak, "-")
		log := captureLog(t)
		recoverFile(t, projects, state)
		wantState(t, projects, state, "2:/b\n", "-", bak)
		wantNoBak(t, state)
		if out := log.String(); !strings.Contains(out, "level=INFO") || strings.Contains(out, "level=WARN") {
			t.Errorf("log = %q", out)
		}
	})
	// The .pending is newer and wins; the .bak is set aside, not deleted.
	t.Run("with a pending one", func(t *testing.T) {
		projects, state := earlier(t, "", "9:/older\n", bak)
		old := filepath.Join(state, "projects.bak.old")
		log := captureLog(t)
		recoverFile(t, projects, state)
		wantState(t, projects, state, bak, "-", bak)
		wantNoBak(t, state)
		if got := readFile(t, old); got != "9:/older\n" {
			t.Errorf(".bak.old = %q", got)
		}
		if out := log.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, old) {
			t.Errorf("log = %q", out)
		}
	})
	t.Run("with a pending one and an older set aside", func(t *testing.T) {
		projects, state := earlier(t, "", "9:/older\n", bak)
		old := filepath.Join(state, "projects.bak.old")
		writeString(t, old, "8:/oldest\n")
		log := captureLog(t)
		recoverFile(t, projects, state)
		wantState(t, projects, state, bak, "-", bak)
		if a, b := readFile(t, filepath.Join(state, "projects.bak")), readFile(t, old); a != "9:/older\n" || b != "8:/oldest\n" {
			t.Errorf(".bak = %q .bak.old = %q", a, b)
		}
		if out := log.String(); !strings.Contains(out, "level=WARN") || !strings.Contains(out, old) {
			t.Errorf("log = %q", out)
		}
	})
}

func TestWritersIgnoreAnEarlierBackup(t *testing.T) {
	projects, state := earlier(t, "", goodProjects, "-")
	_, projid := mappingFiles(t, "", "")
	addProjects(t, projects, projid, state, nil, "c")
	if got := readFile(t, projects); got != "11:/c\n" {
		t.Errorf("projects = %q", got)
	}
	if got := readFile(t, filepath.Join(state, "projects.bak")); got != goodProjects {
		t.Errorf("backup = %q", got)
	}
}

// A finished rewrite leaves no .pending.
func TestFinishedRewriteLeavesNoPending(t *testing.T) {
	for name, w := range mappingWriters {
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, goodProjects, goodProjid)
			state := t.TempDir()
			if err := w.write(projects, projid, state); err != nil {
				t.Fatal(err)
			}
			if left, err := filepath.Glob(filepath.Join(state, "*.pending*")); err != nil || len(left) != 0 {
				t.Errorf("left %v %v", left, err)
			}
		})
	}
}

// A second removal from the same file must not replace a stuck backup.
func TestStuckBackupStopsAMultiIDRetire(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	projects, projid := mappingFiles(t, "1:/a\n2:/b\n3:/z\n", "pv_a:1\npv_b:2\n")
	state := t.TempDir()
	writeString(t, filepath.Join(state, mappingLockName), "")
	t.Cleanup(func() { _ = os.Chmod(state, 0o755) })
	duringRewrite(t, func() {
		if err := os.Chmod(state, 0o555); err != nil {
			t.Fatal(err)
		}
	})
	claim := ProjectClaim{IDs: []string{"1", "2"}, Names: []string{"pv_a", "pv_b"}, Paths: []string{"/a", "/b"}}
	if err := RetireProjects(claim, projects, projid, state); !errors.Is(err, ErrRestoreFailed) {
		t.Fatalf("err = %v, want ErrRestoreFailed", err)
	}
	if p, i := readFile(t, projects), readFile(t, projid); p != "2:/b\n3:/z\n" || i != "pv_a:1\npv_b:2\n" {
		t.Errorf("projects = %q projid = %q", p, i)
	}
}

// A restore that finds no space gives up the previous copy and tries again.
func TestFullDiskRestoreGivesUpThePreviousCopy(t *testing.T) {
	for _, errno := range []syscall.Errno{syscall.ENOSPC, syscall.EDQUOT} {
		t.Run(errno.Error(), func(t *testing.T) {
			target, state := backupFixture(t, "", goodProjects, "0:/older\n")
			prev := restoreFaultForTest
			t.Cleanup(func() { restoreFaultForTest = prev })
			restoreFaultForTest = func() error {
				if _, err := os.Stat(filepath.Join(state, "projects.prev")); err != nil {
					return nil
				}
				return &os.PathError{Op: "write", Path: target, Err: errno}
			}
			recoverFile(t, target, state)
			wantState(t, target, state, goodProjects, "-", goodProjects)
		})
	}
}

// onRenameSync runs f before each directory sync; its error replaces the sync.
func onRenameSync(t *testing.T, f func(dir string) error) {
	t.Helper()
	prev := renameSyncForTest
	t.Cleanup(func() { renameSyncForTest = prev })
	renameSyncForTest = f
}

// The rename that made .pending may not be durable yet, and a restore truncates.
func TestRestoreSyncsTheBackupFirst(t *testing.T) {
	t.Run("order", func(t *testing.T) {
		target, state := backupFixture(t, "", goodProjects, "-")
		var seen []string
		onRenameSync(t, func(string) error {
			seen = append(seen, readFile(t, target))
			return nil
		})
		recoverFile(t, target, state)
		// Before the restore, and after retiring the backup.
		if want := []string{"", goodProjects}; !slices.Equal(seen, want) {
			t.Errorf("synced over %q, want %q", seen, want)
		}
	})
	t.Run("failure", func(t *testing.T) {
		target, state := backupFixture(t, "", goodProjects, "-")
		onRenameSync(t, func(string) error { return syscall.EIO })
		err := RecoverProjectFile(target, state)
		if !errors.Is(err, ErrRestoreFailed) || !errors.Is(err, syscall.EIO) {
			t.Errorf("err = %v", err)
		}
		wantState(t, target, state, "", goodProjects, "-")
	})
}

// A directory that cannot be opened cannot be synced after the rename.
func TestBackupIsNotRetiredWithoutADirectoryToSync(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	_, state := backupFixture(t, "", goodProjects, "-")
	t.Cleanup(func() { _ = os.Chmod(state, 0o755) })
	if err := os.Chmod(state, 0o333); err != nil {
		t.Fatal(err)
	}
	pending := filepath.Join(state, "projects.pending")
	if err := retireBackup(pending, filepath.Join(state, "projects.prev")); !errors.Is(err, os.ErrPermission) {
		t.Errorf("err = %v, want permission denied", err)
	}
	if got := readFile(t, pending); got != goodProjects {
		t.Errorf("pending = %q", got)
	}
}

func TestFailedSyncOfARetiredBackupWarnsOfTheRisk(t *testing.T) {
	target, state := backupFixture(t, goodProjects, "-", "-")
	log := captureLog(t)
	duringRewrite(t, func() { onRenameSync(t, func(string) error { return syscall.EIO }) })
	if err := removeLineFromFile(target, "1:", state); err != nil {
		t.Fatal(err)
	}
	if out := log.String(); !strings.Contains(out, "power loss") || !strings.Contains(out, "lines added since") {
		t.Errorf("log = %q", out)
	}
}

// Only a file that is certainly not there counts as no earlier backup.
func TestEarlierBackupThatCannotBeExamined(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	for name, c := range map[string]struct {
		content string
		stops   bool
	}{
		"empty":       {"", true},
		"malformed":   {"stray\n", true},
		"well formed": {"2:/b\n", false},
	} {
		t.Run(name, func(t *testing.T) {
			target, state := earlier(t, c.content, goodProjects, "-")
			t.Cleanup(func() { _ = os.Chmod(state, 0o755) })
			if err := os.Chmod(state, 0); err != nil {
				t.Fatal(err)
			}
			log := captureLog(t)
			err := adoptEarlierBackup(target, state)
			if c.stops {
				if !errors.Is(err, ErrRestoreFailed) || !errors.Is(err, os.ErrPermission) {
					t.Errorf("err = %v", err)
				}
			} else if err != nil || !strings.Contains(log.String(), "level=WARN") {
				t.Errorf("err = %v, log = %q", err, log)
			}
		})
	}
}

// The takeover is durable before anything relies on it.
func TestEarlierBackupTakeoverIsSynced(t *testing.T) {
	t.Run("synced", func(t *testing.T) {
		target, state := earlier(t, "", goodProjects, "-")
		var seen []string
		onRenameSync(t, func(dir string) error {
			seen = append(seen, dir, readFile(t, filepath.Join(dir, "projects.pending")))
			return nil
		})
		if err := adoptEarlierBackup(target, state); err != nil {
			t.Fatal(err)
		}
		if want := []string{state, goodProjects}; !slices.Equal(seen, want) {
			t.Errorf("synced %q, want %q", seen, want)
		}
	})
	t.Run("failure", func(t *testing.T) {
		target, state := earlier(t, "", goodProjects, "-")
		onRenameSync(t, func(string) error { return syscall.EIO })
		err := adoptEarlierBackup(target, state)
		if !errors.Is(err, ErrRestoreFailed) || !errors.Is(err, syscall.EIO) {
			t.Errorf("err = %v", err)
		}
		wantState(t, target, state, "", goodProjects, "-")
	})
}
