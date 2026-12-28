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

// D3: writers of projects and projid hold an advisory flock(2) on a dedicated
// lock file in the state directory from their first read to their last write
// (#316).
//
// Reason: the agent and the cleanup command are separate processes, and a line
// appended between a removal's read and its in-place rewrite was lost, which
// could be a live volume's. Not the mapping files themselves: they are
// world-readable and flock works on a read-only descriptor, so any local user
// could hold the lock and fail every quota write. The lock file is 0600 in a
// directory both processes already use (no mount or chart change). One lock for
// both files leaves no lock order; the kernel drops it when its holder dies.
// Only the outermost writer takes it: a second descriptor in the same process
// would wait for the first. No command and no Kubernetes call runs under it.
// The lock file is never removed: a writer holding the old inode would not
// exclude one that created a new one.
//
// Cost: processes with different --state-dir values, or an empty one, do not
// exclude each other, nor is an editor or script that does not take the lock. A
// writer waits up to mappingLockTimeout and then fails, writing nothing. With
// no usable lock file (an empty state directory, one that cannot be created or
// is not a directory, a lock file that cannot be opened, a filesystem that
// cannot lock) it writes unlocked after one warning, as before this lock
// existed: refusing would stop applying quotas on a node that worked. A state
// directory that cannot be searched, or whose parent cannot, is not one of
// these: it may hold a .pending, so writers and the start refuse (D4). This
// assumes a root-owned state directory, so that an unprivileged user cannot
// bring those conditions about.
// Running out of file descriptors (EMFILE, ENFILE) passes, and needs no access
// to that directory: the writer fails.
//
// Escape hatch: a lock that stays held has a live holder (`lslocks`, or `fuser`
// on the lock file); end that process.

// mappingLockName is the lock file's name in the state directory.
const mappingLockName = "mapping-files.lock"

// ErrMappingFilesLocked means another process kept the lock past the wait.
var ErrMappingFilesLocked = errors.New("another process is writing the mapping files")

var (
	mappingLockTimeout = 10 * time.Second
	mappingLockRetry   = 20 * time.Millisecond

	// Test seams: the flock call, a writer finding the lock taken, and a
	// removal between its read and its rewrite.
	flockFile              = syscall.Flock
	mappingLockBusyForTest = func() {}
	beforeRewriteForTest   = func() {}
	warnUnlockedOnce       sync.Once
)

// lockMappings takes the lock of stateDir and returns the unlock.
func lockMappings(stateDir string) (unlock func(), err error) {
	f, err := openLockFile(stateDir)
	if errors.Is(err, syscall.EMFILE) || errors.Is(err, syscall.ENFILE) {
		return nil, fmt.Errorf("open mapping lock: %w", err)
	}
	if err != nil {
		// Where it cannot be searched the writers refuse (D4): nothing is
		// written unlocked, so nothing says so.
		if !unsearchable(stateDir) {
			warnUnlocked(stateDir, err)
		}
		return func() {}, nil
	}
	// Closing the only descriptor releases the lock.
	unlock = func() { _ = f.Close() }

	for deadline := time.Now().Add(mappingLockTimeout); ; time.Sleep(mappingLockRetry) {
		err := flockFile(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		switch {
		case err == nil:
			return unlock, nil
		case cannotLock(err):
			warnUnlocked(stateDir, err)
			return unlock, nil
		case !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR):
			unlock()
			return nil, fmt.Errorf("lock %s: %w", f.Name(), err)
		}
		mappingLockBusyForTest()
		if time.Now().After(deadline) {
			unlock()
			return nil, fmt.Errorf("%w: %s still locked after %s", ErrMappingFilesLocked, f.Name(), mappingLockTimeout)
		}
	}
}

// unsearchable reports that the files in stateDir cannot even be looked up.
func unsearchable(stateDir string) bool {
	if stateDir == "" {
		return false
	}
	// #nosec G703 -- a fixed name in the operator-configured state directory
	_, err := os.Lstat(filepath.Join(stateDir, mappingLockName))
	return err != nil && !absent(err)
}

// openLockFile opens the lock file of stateDir, creating both as needed, and
// makes sure nobody but its owner can open it, and so hold the lock.
func openLockFile(stateDir string) (*os.File, error) {
	if stateDir == "" {
		return nil, errors.New("no state directory")
	}
	// #nosec G301 G703 -- the operator-configured state directory, as for the backups
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		return nil, err
	}
	// #nosec G304 G703 -- a fixed name in the operator-configured state directory
	f, err := os.OpenFile(filepath.Join(stateDir, mappingLockName),
		os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err == nil && fi.Mode().Perm()&0077 != 0 {
		err = f.Chmod(0600)
	}
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	return f, nil
}

func warnUnlocked(stateDir string, err error) {
	warnUnlockedOnce.Do(func() {
		slog.Warn("Cannot lock the mapping files; writing them without a lock, so do not run cleanup while the agent is applying quotas",
			"stateDir", stateDir, "error", err)
	})
}

// cannotLock reports an error that no retry will change.
func cannotLock(err error) bool {
	for _, target := range []error{syscall.ENOLCK, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}
