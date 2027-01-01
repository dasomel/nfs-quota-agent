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

func TestCheckExt4QuotaAvailable(t *testing.T) {
	t.Run("setquota missing", func(t *testing.T) {
		r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			return nil, errors.New("not found")
		}}
		withFakeRunner(t, r)

		err := CheckExt4QuotaAvailable("/data")
		if err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(err.Error(), "setquota command not found") {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("prjquota enabled", func(t *testing.T) {
		r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			if name == "setquota" {
				return []byte("setquota version"), nil
			}
			return []byte("rw,relatime,prjquota"), nil
		}}
		withFakeRunner(t, r)

		if err := CheckExt4QuotaAvailable("/data"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("prjquota missing still succeeds", func(t *testing.T) {
		r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			if name == "setquota" {
				return []byte("setquota version"), nil
			}
			return []byte("rw,relatime"), nil
		}}
		withFakeRunner(t, r)

		if err := CheckExt4QuotaAvailable("/data"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("findmnt failure still succeeds", func(t *testing.T) {
		r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			if name == "setquota" {
				return []byte("setquota version"), nil
			}
			return nil, errors.New("findmnt failed")
		}}
		withFakeRunner(t, r)

		if err := CheckExt4QuotaAvailable("/data"); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	t.Run("invalid quotaPath returns error and zero exec calls", func(t *testing.T) {
		r := &fakeRunner{}
		withFakeRunner(t, r)

		err := CheckExt4QuotaAvailable("/data proj")
		if err == nil {
			t.Fatal("expected error from quotaPath validation")
		}
		if !strings.Contains(err.Error(), "invalid quotaPath") {
			t.Errorf("unexpected error: %v", err)
		}
		if len(r.calls) != 0 {
			t.Errorf("expected zero exec calls, got %d", len(r.calls))
		}
	})
}

func TestApplyExt4Quota(t *testing.T) {
	t.Run("success via chattr -R", func(t *testing.T) {
		dir := t.TempDir()
		r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			return []byte("ok"), nil
		}}
		withFakeRunner(t, r)

		err := ApplyExt4Quota("/data", "/data/proj1", "proj1", 2001, 4*1024*1024,
			filepath.Join(dir, "projects"), filepath.Join(dir, "projid"), t.TempDir())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		if len(r.calls) != 2 {
			t.Fatalf("expected chattr + setquota calls, got %d: %+v", len(r.calls), r.calls)
		}
		if r.calls[0].name != "setquota" {
			t.Errorf("expected setquota first, got %s", r.calls[0].name)
		}
		if r.calls[1].name != "chattr" {
			t.Errorf("expected chattr second, got %s", r.calls[1].name)
		}
		wantSizeKB := "4096"
		if !containsArg(r.calls[0].args, wantSizeKB) {
			t.Errorf("expected setquota args to contain hard limit %q, got %+v", wantSizeKB, r.calls[0].args)
		}
	})

	t.Run("chattr -R fails, falls back to per-directory walk", func(t *testing.T) {
		dir := t.TempDir()
		projPath := filepath.Join(dir, "projdir")
		if err := makeDirWithSubdir(projPath); err != nil {
			t.Fatalf("setup failed: %v", err)
		}

		r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			if name == "chattr" && containsArg(args, "-R") {
				return []byte("chattr -R failed"), errors.New("boom")
			}
			return []byte("ok"), nil
		}}
		withFakeRunner(t, r)

		err := ApplyExt4Quota("/data", projPath, "proj2", 2002, 1024,
			filepath.Join(dir, "projects"), filepath.Join(dir, "projid"), t.TempDir())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		// Expect: failed chattr -R, then a chattr per directory entry (walk), then setquota.
		var chattrCalls, setquotaCalls int
		for _, c := range r.calls {
			switch c.name {
			case "chattr":
				chattrCalls++
			case "setquota":
				setquotaCalls++
			}
		}
		if chattrCalls < 2 {
			t.Errorf("expected at least 2 chattr calls (failed -R plus walk fallback), got %d", chattrCalls)
		}
		if setquotaCalls != 1 {
			t.Errorf("expected 1 setquota call, got %d", setquotaCalls)
		}
	})

	t.Run("walk fallback tags regular files without +P and skips symlinks and invalid names", func(t *testing.T) {
		// #393: on Linux e2fsprogs, `chattr -R +P -p <id> <dir>` exits 1 with
		// EOPNOTSUPP on regular files because +P is directory-only. The walk
		// fallback must tag regular files with `-p <id>` (no +P), tag
		// directories with `+P -p <id>`, and skip symlinks and invalid names.
		dir := t.TempDir()
		projPath := filepath.Join(dir, "projdir")
		subDir := filepath.Join(projPath, "sub")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		topFile := filepath.Join(projPath, "data.bin")
		nestedFile := filepath.Join(subDir, "nested.bin")
		badFile := filepath.Join(projPath, "bad file.bin")
		outsideTarget := filepath.Join(t.TempDir(), "outside.bin")
		linkFile := filepath.Join(projPath, "link.bin")
		for _, f := range []string{topFile, nestedFile, badFile, outsideTarget} {
			if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
				t.Fatalf("write %s: %v", f, err)
			}
		}
		if err := os.Symlink(outsideTarget, linkFile); err != nil {
			t.Fatalf("symlink: %v", err)
		}

		r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			if name == "chattr" && containsArg(args, "-R") {
				return []byte("Operation not supported"), errors.New("exit status 1")
			}
			return []byte("ok"), nil
		}}
		withFakeRunner(t, r)

		err := ApplyExt4Quota("/data", projPath, "proj-files", 2011, 20*1024*1024,
			filepath.Join(dir, "projects"), filepath.Join(dir, "projid"), t.TempDir())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		got := make(map[string]string)
		for _, c := range r.calls {
			if c.name != "chattr" || containsArg(c.args, "-R") {
				continue
			}
			target := c.args[len(c.args)-1]
			if target == linkFile || target == outsideTarget || target == badFile {
				t.Fatalf("chattr must not be called on %q (args=%v)", target, c.args)
			}
			got[target] = strings.Join(c.args[:len(c.args)-1], " ")
		}

		for _, d := range []string{projPath, subDir} {
			if want := "+P -p 2011"; got[d] != want {
				t.Errorf("dir %s: got args %q, want %q", d, got[d], want)
			}
		}
		for _, f := range []string{topFile, nestedFile} {
			if want := "-p 2011"; got[f] != want {
				t.Errorf("file %s: got args %q, want %q", f, got[f], want)
			}
		}
		if len(got) != 4 {
			t.Errorf("expected exactly 4 chattr walk calls (2 dirs + 2 files), got %d: %v", len(got), got)
		}
	})

	t.Run("walk fallback does not descend into symlinked directories", func(t *testing.T) {
		dir := t.TempDir()
		projPath := filepath.Join(dir, "projdir")
		outsideDir := filepath.Join(t.TempDir(), "outside")
		if err := os.MkdirAll(projPath, 0o755); err != nil {
			t.Fatalf("mkdir projPath: %v", err)
		}
		if err := os.MkdirAll(outsideDir, 0o755); err != nil {
			t.Fatalf("mkdir outsideDir: %v", err)
		}
		outsideFile := filepath.Join(outsideDir, "secret.bin")
		if err := os.WriteFile(outsideFile, []byte("x"), 0o644); err != nil {
			t.Fatalf("write outsideFile: %v", err)
		}
		linkDir := filepath.Join(projPath, "linkdir")
		if err := os.Symlink(outsideDir, linkDir); err != nil {
			t.Fatalf("symlink dir: %v", err)
		}

		r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			if name == "chattr" && containsArg(args, "-R") {
				return []byte("Operation not supported"), errors.New("exit status 1")
			}
			return []byte("ok"), nil
		}}
		withFakeRunner(t, r)

		err := ApplyExt4Quota("/data", projPath, "proj-linkdir", 2012, 20*1024*1024,
			filepath.Join(dir, "projects"), filepath.Join(dir, "projid"), t.TempDir())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, c := range r.calls {
			if c.name != "chattr" || containsArg(c.args, "-R") {
				continue
			}
			target := c.args[len(c.args)-1]
			if target == linkDir || target == outsideDir || strings.HasPrefix(target, outsideDir+string(filepath.Separator)) || strings.HasPrefix(target, linkDir+string(filepath.Separator)) {
				t.Fatalf("chattr must not touch symlinked directory or its contents: %q", target)
			}
		}
	})

	t.Run("root chattr failure still errors even when child file and subdir succeed", func(t *testing.T) {
		dir := t.TempDir()
		projPath := filepath.Join(dir, "projdir")
		subDir := filepath.Join(projPath, "sub")
		if err := os.MkdirAll(subDir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		topFile := filepath.Join(projPath, "data.bin")
		if err := os.WriteFile(topFile, []byte("x"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}

		r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			if name == "chattr" && (containsArg(args, "-R") || args[len(args)-1] == projPath) {
				return []byte("chattr failed"), errors.New("exit status 1")
			}
			return []byte("ok"), nil
		}}
		withFakeRunner(t, r)

		err := ApplyExt4Quota("/data", projPath, "proj-root-fail", 2013, 1024,
			filepath.Join(dir, "projects"), filepath.Join(dir, "projid"), t.TempDir())
		if err == nil {
			t.Fatal("expected error when root directory chattr fails even if children succeed")
		}
	})

	t.Run("skips an invalid path discovered during the walk fallback instead of passing it to chattr", func(t *testing.T) {
		// A subdirectory name a tenant wrote into their own volume can
		// legally contain a space, even though validateQuotaArg rejects
		// it as an argv value -- #7's independent review flagged this
		// walk fallback as reaching defaultRunner.Run with a discovered
		// path that was never validated. This must skip that one entry
		// (not fail the walk, not pass the invalid path to chattr), while
		// still successfully projecting the root and every valid entry.
		dir := t.TempDir()
		projPath := filepath.Join(dir, "projdir")
		if err := makeDirWithSubdir(projPath); err != nil {
			t.Fatalf("setup failed: %v", err)
		}
		badSubdir := filepath.Join(projPath, "bad dir")
		if err := os.MkdirAll(badSubdir, 0o755); err != nil {
			t.Fatalf("mkdir bad subdir: %v", err)
		}

		r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			if name == "chattr" && containsArg(args, "-R") {
				return []byte("chattr -R failed"), errors.New("boom")
			}
			return []byte("ok"), nil
		}}
		withFakeRunner(t, r)

		err := ApplyExt4Quota("/data", projPath, "proj-invalid-walk", 2010, 1024,
			filepath.Join(dir, "projects"), filepath.Join(dir, "projid"), t.TempDir())
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}

		for _, c := range r.calls {
			if c.name != "chattr" {
				continue
			}
			for _, arg := range c.args {
				if arg == badSubdir {
					t.Fatalf("chattr was called with the invalid path %q, want it skipped", badSubdir)
				}
			}
		}

		var rootProjected bool
		for _, c := range r.calls {
			if c.name == "chattr" && containsArg(c.args, projPath) {
				rootProjected = true
			}
		}
		if !rootProjected {
			t.Fatalf("expected the root directory to still be chattr'd despite the invalid sibling entry")
		}
	})

	t.Run("both chattr -R and the per-directory walk fail on the target directory itself", func(t *testing.T) {
		// #10: previously ApplyExt4Quota swallowed every chattr failure
		// unconditionally and fell through to setquota regardless, so a
		// setquota success could report "applied" while zero bytes under
		// path were actually accounted to the project (the walk continues
		// past a failed entry rather than aborting). Now the root
		// directory itself must actually get +P set via one of the two
		// attempts, or ApplyExt4Quota must fail rather than claim success
		// on a quota that can never be enforced.
		dir := t.TempDir()
		projPath := filepath.Join(dir, "projdir")
		if err := makeDirWithSubdir(projPath); err != nil {
			t.Fatalf("setup failed: %v", err)
		}

		r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			if name == "chattr" {
				return []byte("chattr failed"), errors.New("boom")
			}
			return []byte("ok"), nil
		}}
		withFakeRunner(t, r)

		err := ApplyExt4Quota("/data", projPath, "proj-fail", 2099, 1024,
			filepath.Join(dir, "projects"), filepath.Join(dir, "projid"), t.TempDir())
		if err == nil {
			t.Fatal("expected error when chattr never succeeds for the target directory")
		}
		if !strings.Contains(err.Error(), "chattr") {
			t.Errorf("expected error to mention chattr, got: %v", err)
		}

		// The limit set before this failure is on an ID nothing is bound to.
	})

	t.Run("setquota failure propagates", func(t *testing.T) {
		dir := t.TempDir()
		r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			if name == "setquota" {
				return []byte("setquota failed output"), errors.New("boom")
			}
			return []byte("ok"), nil
		}}
		withFakeRunner(t, r)

		err := ApplyExt4Quota("/data", "/data/proj3", "proj3", 2003, 1024,
			filepath.Join(dir, "projects"), filepath.Join(dir, "projid"), t.TempDir())
		if err == nil {
			t.Fatal("expected error")
		}
		if !strings.Contains(err.Error(), "failed to set quota limit") {
			t.Errorf("unexpected error: %v", err)
		}
	})

	t.Run("AddProject failure prevents any exec call", func(t *testing.T) {
		r := &fakeRunner{fn: func(name string, args ...string) ([]byte, error) {
			return []byte("ok"), nil
		}}
		withFakeRunner(t, r)

		badPath := t.TempDir()
		err := ApplyExt4Quota("/data", "/data/proj4", "proj4", 2004, 1024, badPath, filepath.Join(badPath, "projid"), t.TempDir())
		if err == nil {
			t.Fatal("expected error from AddProject")
		}
		if len(r.calls) != 0 {
			t.Errorf("expected no exec calls when AddProject fails, got %d", len(r.calls))
		}
	})

	t.Run("invalid path returns error and zero exec calls", func(t *testing.T) {
		r := &fakeRunner{}
		withFakeRunner(t, r)

		dir := t.TempDir()
		err := ApplyExt4Quota("/data", "/data/proj ect5", "proj5", 2005, 1024, filepath.Join(dir, "projects"), filepath.Join(dir, "projid"), t.TempDir())
		if err == nil {
			t.Fatal("expected error from path validation")
		}
		if !strings.Contains(err.Error(), "invalid path") {
			t.Errorf("unexpected error: %v", err)
		}
		if len(r.calls) != 0 {
			t.Errorf("expected zero exec calls, got %d", len(r.calls))
		}
	})

	t.Run("invalid name returns error and zero exec calls", func(t *testing.T) {
		r := &fakeRunner{}
		withFakeRunner(t, r)

		dir := t.TempDir()
		err := ApplyExt4Quota("/data", "/data/proj5", "proj\"5", 2005, 1024, filepath.Join(dir, "projects"), filepath.Join(dir, "projid"), t.TempDir())
		if err == nil {
			t.Fatal("expected error from name validation")
		}
		if !strings.Contains(err.Error(), "invalid projectName") {
			t.Errorf("unexpected error: %v", err)
		}
		if len(r.calls) != 0 {
			t.Errorf("expected zero exec calls, got %d", len(r.calls))
		}
	})

	t.Run("invalid quotaPath returns error and zero exec calls", func(t *testing.T) {
		r := &fakeRunner{}
		withFakeRunner(t, r)

		dir := t.TempDir()
		err := ApplyExt4Quota("/data proj", "/data/proj6", "proj6", 2006, 1024, filepath.Join(dir, "projects"), filepath.Join(dir, "projid"), t.TempDir())
		if err == nil {
			t.Fatal("expected error from quotaPath validation")
		}
		if !strings.Contains(err.Error(), "invalid quotaPath") {
			t.Errorf("unexpected error: %v", err)
		}
		if len(r.calls) != 0 {
			t.Errorf("expected zero exec calls, got %d", len(r.calls))
		}
	})
}
