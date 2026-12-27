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
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// D3: writers of projects and projid hold an advisory flock(2) on the projects
// file from their first read to their last write (#316).
//
// Reason: the agent and the cleanup command are separate processes, and a line
// appended between a removal's read and its in-place rewrite was lost, which
// could be a live volume's. The projects file is the one inode every container
// and the host share through the bind mounts, so no lock file, mount or chart
// change is needed; one lock for both files leaves no lock order; the kernel
// drops it when its holder dies. Only the outermost writer takes it: a second
// descriptor in the same process would wait for the first. No command and no
// Kubernetes call runs under it.
//
// Cost: an editor or script that does not take the lock is not excluded. A
// writer waits up to mappingLockTimeout and then fails, writing nothing. Where
// the filesystem cannot lock, it writes unlocked after one warning, as before
// this lock existed: refusing would stop applying quotas on a node that worked.
// A removal does not create a missing projects file, so it runs unlocked then
// (the chart creates it).
//
// Escape hatch: a lock that stays held has a live holder (`lslocks`, or `fuser
// /etc/projects`); end that process.

// ErrMappingFilesLocked means another process kept the lock past the wait.
var ErrMappingFilesLocked = errors.New("another process is writing the mapping files")

var (
	mappingLockTimeout = 10 * time.Second
	mappingLockRetry   = 20 * time.Millisecond

	// Test seams: the flock call, a writer finding the lock taken, and a
	// removal between its read and its rewrite.
	flockFile               = syscall.Flock
	mappingLockBusyForTest  = func() {}
	beforeRewriteForTest    = func() {}
	warnLockUnsupportedOnce sync.Once
)

// lockMappings locks projectsFile and returns the unlock. create makes a
// missing file; without it a missing file is left missing and nothing locked.
func lockMappings(projectsFile string, create bool) (unlock func(), err error) {
	// Read-only is enough for flock on a local filesystem, and leaves it to the
	// write itself to report a file that cannot be written.
	flags := os.O_RDONLY
	if create {
		flags |= os.O_CREATE
	}
	// #nosec G302 G703 -- an operator-configured path; /etc/projects is world-readable
	f, err := os.OpenFile(filepath.Clean(projectsFile), flags, 0644)
	if err != nil {
		if !create && os.IsNotExist(err) {
			return func() {}, nil
		}
		return nil, fmt.Errorf("lock %s: %w", projectsFile, err)
	}
	// Closing the only descriptor releases the lock.
	unlock = func() { _ = f.Close() }

	for deadline := time.Now().Add(mappingLockTimeout); ; time.Sleep(mappingLockRetry) {
		err := flockFile(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return unlock, nil
		case cannotLock(err):
			warnLockUnsupportedOnce.Do(func() {
				slog.Warn("Filesystem cannot lock the mapping files; writing them without a lock, so do not run cleanup while the agent is applying quotas",
					"file", projectsFile, "error", err)
			})
			return unlock, nil
		case !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR):
			unlock()
			return nil, fmt.Errorf("lock %s: %w", projectsFile, err)
		}
		mappingLockBusyForTest()
		if time.Now().After(deadline) {
			unlock()
			return nil, fmt.Errorf("%w: %s still locked after %s", ErrMappingFilesLocked, projectsFile, mappingLockTimeout)
		}
	}
}

// cannotLock reports an error that no retry will change. EBADF is how NFS,
// which emulates flock with fcntl, refuses a lock on a read-only descriptor.
func cannotLock(err error) bool {
	for _, target := range []error{syscall.ENOLCK, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS, syscall.EBADF} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}
