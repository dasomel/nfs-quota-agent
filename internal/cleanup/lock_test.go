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

package cleanup

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// While another process holds the mapping-file lock, a dry run neither needs it
// nor changes anything, and a removal keeps the lines and says why.
func TestCleanupWithTheMappingFilesLocked(t *testing.T) {
	h := newHostLayout(t, nfsPV("pv-live", "/exports/live"))
	gone, live := h.agentEntry("pv_gone", "gone"), h.agentEntry("pv_pv_live", "live")
	h.write(t, gone, live)
	stubQuota(t, &quotaStub{fsType: "ext4", plain: "pv_gone -- 4 0 102400 1 0 0\n"})
	before := readFile(t, h.opts.ProjectsFile) + readFile(t, h.opts.ProjidFile)

	h.opts.StateDir = t.TempDir()
	// The lock file of quota D3.
	holder, err := os.OpenFile(filepath.Join(h.opts.StateDir, "mapping-files.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = holder.Close() }()
	if err := syscall.Flock(int(holder.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(quota.SetMappingLockTimeoutForTesting(50 * time.Millisecond))

	for _, dryRun := range []bool{true, false} {
		h.opts.DryRun = dryRun
		_, out, err := run(t, h.opts)
		if dryRun && err != nil {
			t.Fatalf("dry run: %v\n%s", err, out)
		}
		if !dryRun && (err == nil || !strings.Contains(err.Error()+out, quota.ErrMappingFilesLocked.Error())) {
			t.Fatalf("err = %v, want the lock named\n%s", err, out)
		}
		if got := readFile(t, h.opts.ProjectsFile) + readFile(t, h.opts.ProjidFile); got != before {
			t.Fatalf("dryRun=%v: files = %q, want %q", dryRun, got, before)
		}
	}
}
