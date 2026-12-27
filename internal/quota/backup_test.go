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
	"bytes"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// wantState checks the target and its two copies; "-" means absent.
func wantState(t *testing.T, target, state, want, bak, prev string) {
	t.Helper()
	for path, w := range map[string]string{
		target: want,
		filepath.Join(state, filepath.Base(target)+".bak"):  bak,
		filepath.Join(state, filepath.Base(target)+".prev"): prev,
	} {
		got, err := os.ReadFile(path)
		switch {
		case w == "-":
			if !os.IsNotExist(err) {
				t.Errorf("%s = %q (%v), want absent", filepath.Base(path), got, err)
			}
		case err != nil || string(got) != w:
			t.Errorf("%s = %q (%v), want %q", filepath.Base(path), got, err, w)
		}
	}
}

// backupFixture returns a projects file and a state directory holding the
// given copies; "-" leaves one out.
func backupFixture(t *testing.T, content, bak, prev string) (target, state string) {
	t.Helper()
	target, state = filepath.Join(t.TempDir(), "projects"), t.TempDir()
	for path, c := range map[string]string{
		target:                                content,
		filepath.Join(state, "projects.bak"):  bak,
		filepath.Join(state, "projects.prev"): prev,
	} {
		if c != "-" {
			writeString(t, path, c)
		}
	}
	return target, state
}

func recoverFile(t *testing.T, target, state string) {
	t.Helper()
	if err := RecoverProjectFile(target, state); err != nil {
		t.Fatal(err)
	}
}

// #359: a removal that empties the file is not undone by the next start.
func TestRecoverKeepsAnEmptyingRemoval(t *testing.T) {
	target, state := backupFixture(t, "1:/a\n", "-", "0:/older\n")
	if err := removeLineFromFile(target, "1:", state); err != nil {
		t.Fatal(err)
	}
	wantState(t, target, state, "", "-", "1:/a\n")
	recoverFile(t, target, state)
	wantState(t, target, state, "", "-", "1:/a\n")
}

// #359: a line broken long after a rewrite does not bring an old copy back.
func TestRecoverDoesNotRestoreOverALaterEdit(t *testing.T) {
	target, state := backupFixture(t, "1:/a\n2:/b\n", "-", "-")
	if err := removeLineFromFile(target, "1:", state); err != nil {
		t.Fatal(err)
	}
	later := "2:/b\n3:/added\nstray\n"
	writeString(t, target, later)
	recoverFile(t, target, state)
	wantState(t, target, state, later, "-", "1:/a\n2:/b\n")
}

func TestInterruptedRewrite(t *testing.T) {
	const old = "1:/a\n2:/b\n"
	// The process dies after the backup is synced, before the target is touched.
	t.Run("before the rewrite", func(t *testing.T) {
		target, state := backupFixture(t, old, "-", "-")
		duringRewrite(t, func() { panic("crash") })
		func() {
			defer func() { _ = recover() }()
			_ = removeLineFromFile(target, "1:", state)
		}()
		wantState(t, target, state, old, old, "-")
		recoverFile(t, target, state)
		wantState(t, target, state, old, "-", old)
	})

	// Truncated, cut mid-line, and rewritten in full but not yet retired.
	for name, c := range map[string]struct{ left, want, bak, prev string }{
		"truncated":   {"", old, "-", old},
		"mid-write":   {"2:/b\n3", old, "-", old},
		"not retired": {"2:/b\n", "2:/b\n", "-", old},
	} {
		t.Run(name, func(t *testing.T) {
			target, state := backupFixture(t, c.left, old, "0:/older\n")
			recoverFile(t, target, state)
			wantState(t, target, state, c.want, c.bak, c.prev)
		})
	}

	t.Run("failed rewrite", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores the permission bits")
		}
		target, state := backupFixture(t, old, "-", "0:/older\n")
		if err := os.Chmod(target, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := removeLineFromFile(target, "1:", state); err == nil {
			t.Fatal("no error")
		}
		wantState(t, target, state, old, old, "0:/older\n")
		// The restore fails too: the backup stays for the next start.
		writeString(t, filepath.Join(state, "projects.bak"), old)
		if err := os.Chmod(target, 0o644); err != nil {
			t.Fatal(err)
		}
		writeString(t, target, "")
		if err := os.Chmod(target, 0o444); err != nil {
			t.Fatal(err)
		}
		if err := RecoverProjectFile(target, state); err == nil {
			t.Fatal("no error")
		}
		wantState(t, target, state, "", old, "0:/older\n")
	})
}

func TestRecoverLeavesTheCopiesAlone(t *testing.T) {
	for name, c := range map[string]struct{ content, bak string }{
		"empty backup":   {"1:/a\n", ""},
		"missing target": {"-", "1:/a\n"},
	} {
		t.Run(name, func(t *testing.T) {
			target, state := backupFixture(t, c.content, c.bak, "0:/older\n")
			recoverFile(t, target, state)
			wantState(t, target, state, c.content, c.bak, "0:/older\n")
		})
	}
}

// Neither a partial nor an older file may pass for this rewrite's backup.
func TestUnwritableBackupIsNotKept(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	target, state := backupFixture(t, "1:/a\n2:/b\n", "9:/stale\n", "0:/older\n")
	if err := os.Chmod(filepath.Join(state, "projects.bak"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := removeLineFromFile(target, "1:", state); err != nil {
		t.Fatal(err)
	}
	wantState(t, target, state, "2:/b\n", "-", "0:/older\n")
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prev) })
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	return &buf
}

// The rewrite succeeded, so failing to retire its backup only warns.
func TestRetireFailureOnlyWarns(t *testing.T) {
	target, state := backupFixture(t, "1:/a\n2:/b\n", "-", "-")
	writeString(t, filepath.Join(mkdir(t, state, "projects.prev"), "in-the-way"), "")
	log := captureLog(t)
	if err := removeLineFromFile(target, "1:", state); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, target); got != "2:/b\n" {
		t.Errorf("target = %q", got)
	}
	if !strings.Contains(log.String(), "level=WARN") {
		t.Errorf("log = %q", log)
	}
}

func mkdir(t *testing.T, parent, name string) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRecoverReportsADamagedFileWithoutBackup(t *testing.T) {
	for name, c := range map[string]struct {
		content, prev string
		errors        int
		namesPrev     bool
	}{
		"malformed":            {"1:/a\nstray\n", "-", 1, false},
		"malformed, with prev": {"1:/a\nstray\n", "1:/a\n", 1, true},
		"empty":                {"", "1:/a\n", 0, false},
	} {
		t.Run(name, func(t *testing.T) {
			target, state := backupFixture(t, c.content, "-", c.prev)
			log := captureLog(t)
			recoverFile(t, target, state)
			out := log.String()
			if got := strings.Count(out, "level=ERROR"); got != c.errors {
				t.Fatalf("%d errors, want %d: %s", got, c.errors, out)
			}
			if c.errors > 0 && !strings.Contains(out, target) {
				t.Errorf("file not named: %s", out)
			}
			if got := strings.Contains(out, filepath.Join(state, "projects.prev")); got != c.namesPrev {
				t.Errorf("names prev = %v: %s", got, out)
			}
			wantState(t, target, state, c.content, "-", c.prev)
		})
	}
}

// An unreadable mapping file is not "no project", and with projid unreadable
// neither file is changed.
func TestRemoveProjectByPathReturnsReadErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	for name, unreadable := range map[string]int{"projects": 0, "projid": 1} {
		t.Run(name, func(t *testing.T) {
			projects, projid := mappingFiles(t, "12:/d/a\n", "pv_a:12\n")
			files := []string{projects, projid}
			if err := os.Chmod(files[unreadable], 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(files[unreadable], 0o644) })

			_, _, err := RemoveProjectByPath("/d/a", projects, projid, t.TempDir())
			if !errors.Is(err, os.ErrPermission) {
				t.Errorf("err = %v, want permission denied", err)
			}
			if err := os.Chmod(files[unreadable], 0o644); err != nil {
				t.Fatal(err)
			}
			if p, i := readFile(t, projects), readFile(t, projid); p != "12:/d/a\n" || i != "pv_a:12\n" {
				t.Errorf("projects = %q projid = %q, want them unchanged", p, i)
			}
		})
	}
	// A missing file is no project.
	id, _, err := RemoveProjectByPath("/d/a", filepath.Join(t.TempDir(), "projects"), "projid", t.TempDir())
	if id != "" || err != nil {
		t.Errorf("missing projects file: id %q, err %v", id, err)
	}
}
