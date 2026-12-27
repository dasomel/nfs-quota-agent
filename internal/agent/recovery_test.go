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

package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// Appending to a file whose restore failed would bury the damage.
func TestRun_FailsWhenTheRestoreFails(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores the permission bits")
	}
	f := newEnforceFixture(t, quota.FSTypeXFS)
	a := f.a
	files := map[string]string{a.projectsFile: "", a.projidFile: "pv_a:12\n", filepath.Join(a.stateDir, "projects.pending"): "12:/d/a\n"}
	writeFiles(t, files)
	if err := os.Chmod(a.projectsFile, 0o444); err != nil {
		t.Fatal(err)
	}

	// Ends the sync loop of an agent that wrongly starts.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := a.Run(ctx); !errors.Is(err, quota.ErrRestoreFailed) {
		t.Fatalf("Run = %v, want ErrRestoreFailed", err)
	}
	wantFiles(t, files)
}

// The start stops at the recovery itself, not at some later read.
func TestLoadProjects_StopsAtRecoveryWhenOutOfFiles(t *testing.T) {
	a := newEnforceFixture(t, quota.FSTypeXFS).a
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		t.Fatal(err)
	}
	restore := func() { _ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit) }
	t.Cleanup(restore)
	none := limit
	none.Cur = 0
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &none); err != nil {
		t.Fatal(err)
	}
	err := a.loadProjects()
	restore()
	if !errors.Is(err, syscall.EMFILE) || !strings.Contains(err.Error(), "recover projects file") {
		t.Errorf("loadProjects = %v", err)
	}
}

func TestNotRecovered(t *testing.T) {
	for err, want := range map[error]bool{
		syscall.EMFILE:              true,
		syscall.ENFILE:              true,
		quota.ErrMappingFilesLocked: true,
		quota.ErrRestoreFailed:      true,
		os.ErrPermission:            false,
		syscall.ENOSPC:              false,
	} {
		if got := notRecovered(fmt.Errorf("x: %w", err)); got != want {
			t.Errorf("notRecovered(%v) = %v", err, got)
		}
	}
}
