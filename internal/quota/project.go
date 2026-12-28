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

// Package quota implements commands to configure, update, and remove project quotas
// across various file systems like XFS, ext4, and Btrfs. It manages configurations
// in projects and projid files and invokes command line utilities to enforce limits.
package quota

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
)

// ErrProjectConflict indicates that a requested name/ID/path triple
// disagrees with what the projects or projid file already records for one
// of its keys. Callers can match it with errors.Is instead of parsing
// message strings.
var ErrProjectConflict = errors.New("project identity conflict")

// ErrRestoreFailed means a mapping file has an unfinished rewrite whose backup
// could not be restored and retired. Nothing may be written until it has been.
var ErrRestoreFailed = errors.New("could not restore a mapping file from its backup")

// Test seams of the backup: an error instead of writing, reading or restoring
// it, and the sync of the state directory. Hooks rather than replaceable file
// functions, which widen gosec's taint analysis to every caller.
var (
	backupWriteFaultForTest = func(string) error { return nil }
	backupReadFaultForTest  = func(string) error { return nil }
	restoreFaultForTest     = func() error { return nil }
	renameSyncForTest       = func(string) error { return nil }
)

var warnUnsyncableOnce sync.Once

// AddProject adds a project to the projects and projid files.
//
// The full name/ID/path triple is validated against the current file
// contents before either file is touched: a match on all three is a
// no-op success (this runs every sync and must stay idempotent), and any
// disagreement — projectName already owns a different ID, projectID
// already owns a different name, or projectID already owns a different
// path — is rejected as a unit via ErrProjectConflict, with neither file
// written. Without this upfront check, a conflict caught only by the
// per-file appendToFile write below could still leave projid written and
// projects rejected (or vice versa), producing exactly the half-applied
// state this function exists to prevent.
//
// Order is load-bearing: projid is written first, then projects.
// loadExistingProjectIDs (internal/agent/agent.go) reads projid to decide
// which project IDs are already taken. If a crash happens after the projid
// write but before the projects write, the ID is already reserved and the
// next sync simply re-runs AddProject: the projid write no-ops (the key
// already exists) and projects gets written, so the sequence is
// self-healing. Writing projects first would leave the ID unreserved in
// projid after a crash, letting a different project claim the same ID and
// bleed quota across two paths. Do not reorder these two writes.
func AddProject(path, projectName string, projectID uint32, projectsFile, projidFile, stateDir string) error {
	// Validate here rather than at each argv site: this is the only path by
	// which a name reaches /etc/projid, and a name that breaks that file's
	// format corrupts identity without ever touching a command line.
	if err := validateProjectName(projectName); err != nil {
		return err
	}

	unlock, err := lockMappings(stateDir)
	if err != nil {
		return err
	}
	defer unlock()
	if err := recoverMappings(stateDir, projectsFile, projidFile); err != nil {
		return err
	}
	// Another process may have rewritten a file to the same size within one
	// timestamp tick, which the cache's stat key cannot see (D1).
	invalidateMappingCache(projectsFile)
	invalidateMappingCache(projidFile)

	if err := checkProjectIdentityConflict(path, projectName, projectID, projectsFile, projidFile); err != nil {
		return err
	}

	// Add to projid file: projectName:projectID
	projidEntry := fmt.Sprintf("%s:%d\n", projectName, projectID)
	if err := appendToFile(projidFile, projidEntry, projectName, stateDir); err != nil {
		return err
	}

	// Add to projects file: projectID:path
	projectsEntry := fmt.Sprintf("%d:%s\n", projectID, path)
	if err := appendToFile(projectsFile, projectsEntry, strconv.FormatUint(uint64(projectID), 10), stateDir); err != nil {
		return err
	}

	return nil
}

// syncBeforeAppend makes the retiring of an earlier .pending durable: a writer
// killed between that rename and its sync leaves one that a power loss brings
// back, and restoring it would drop the line about to be added (D4). A failure
// only warns: nothing shows that there was one.
func syncBeforeAppend(stateDir string) {
	if stateDir == "" {
		return
	}
	if err := syncRenamed(stateDir); err != nil && !absent(err) {
		slog.Warn("Failed to sync the state directory before adding a mapping line; a backup retired earlier may come back after a power loss and drop the line",
			"stateDir", stateDir, "error", err)
	}
}

// CheckProjectConflict is nil if AddProject would not refuse the triple as the
// files are now, and writes nothing. Unlike AddProject it takes no lock and
// restores no unfinished rewrite, so AddProject can still answer differently.
func CheckProjectConflict(path, projectName string, projectID uint32, projectsFile, projidFile string) error {
	invalidateMappingCache(projectsFile)
	invalidateMappingCache(projidFile)
	return checkProjectIdentityConflict(path, projectName, projectID, projectsFile, projidFile)
}

// checkProjectIdentityConflict verifies that (path, projectName, projectID)
// agrees with whatever projectsFile and projidFile currently record, without
// writing anything. projidFile and projectsFile are both keyed by project
// ID (ReadProjidFile/ReadProjectsFile already return id -> value maps), so
// the ID-keyed checks are a single map lookup; the name -> ID and path -> ID
// directions each require a scan since neither file carries a reverse
// index.
func checkProjectIdentityConflict(path, projectName string, projectID uint32, projectsFile, projidFile string) error {
	projidByID, err := ReadProjidFile(projidFile) // id -> name
	if err != nil {
		return err
	}
	projectsByID, err := ReadProjectsFile(projectsFile) // id -> path
	if err != nil {
		return err
	}

	idStr := strconv.FormatUint(uint64(projectID), 10)

	for id, name := range projidByID {
		if name == projectName && id != idStr {
			return fmt.Errorf("%w: project name %q is already mapped to id %s in %s, refusing to also map it to id %d",
				ErrProjectConflict, projectName, id, projidFile, projectID)
		}
	}

	// path -> id: the reverse of the id -> path check below. Without this,
	// two AddProject calls for the same path under different ids both pass
	// individually (each id has no prior path recorded yet) and the path
	// ends up listed under both — the case the PV rebind/replacement /
	// nfs.io/project-name-rename in #15's own investigation describes, not
	// a corrupted-file edge case. A directory can only carry one XFS/ext4
	// project id at a time, so the losing entry silently goes stale the
	// moment either id's quota is actually applied, while /etc/projects
	// keeps listing both as if they were live.
	for id, existingPath := range projectsByID {
		if existingPath == path && id != idStr {
			return fmt.Errorf("%w: path %q is already mapped to id %s in %s, refusing to also map it to id %d",
				ErrProjectConflict, path, id, projectsFile, projectID)
		}
	}

	if existingName, ok := projidByID[idStr]; ok && existingName != projectName {
		return fmt.Errorf("%w: project id %d is already mapped to name %q in %s, refusing to remap it to %q",
			ErrProjectConflict, projectID, existingName, projidFile, projectName)
	}

	if existingPath, ok := projectsByID[idStr]; ok && existingPath != path {
		return fmt.Errorf("%w: project id %d is already mapped to path %q in %s, refusing to remap it to %q",
			ErrProjectConflict, projectID, existingPath, projectsFile, path)
	}

	return nil
}

// appendToFile appends an entry to a file if it doesn't already exist. The
// write is fsynced (file and containing directory) before returning success,
// so a caller that gets a nil error knows the bytes reached disk rather than
// just the page cache.
//
// A line already present for searchKey is only treated as a no-op when it
// matches entry exactly (an idempotent re-add); a line present for searchKey
// with a different value — including a bare "searchKey" line with no value
// at all, the shape a write truncated mid-flush leaves behind — is a
// conflict and returns an error wrapping ErrProjectConflict instead of
// silently leaving the stale value in place.
//
// stateDir is synced first, only if the line is going to be written. The caller
// holds the mapping lock (D3).
func appendToFile(filename, entry, searchKey, stateDir string) (err error) {
	// Read existing content
	// #nosec G703 -- operator-configured mapping file
	data, err := os.ReadFile(filename)
	if err != nil && !os.IsNotExist(err) {
		return err
	}

	// Check if entry already exists by looking for searchKey at the start of any line
	prefix := searchKey + ":"
	wantLine := strings.TrimRight(entry, "\n")
	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		// Check the identical-entry case first: entry always carries a
		// "key:value" shape, so a bare marker line (trimmed == searchKey,
		// no colon) can never equal wantLine and always falls through to
		// the conflict below. That matters because a bare marker is what a
		// write truncated mid-flush looks like (cut off right after the
		// key, before the ":value"); treating it as "already exists" would
		// silently accept a corrupt line instead of catching it here.
		if trimmed == wantLine {
			return nil // Identical entry already present
		}
		if trimmed == searchKey || strings.HasPrefix(trimmed, prefix) {
			return fmt.Errorf("%w: %s already has an entry %q, refusing to write conflicting entry %q",
				ErrProjectConflict, filename, trimmed, wantLine)
		}
	}

	// A hand-edited file may lack its final newline; appending as-is would glue
	// the entry onto the last line and lose both.
	if len(data) > 0 && data[len(data)-1] != '\n' {
		entry = "\n" + entry
	}

	syncBeforeAppend(stateDir)

	// Append entry
	// #nosec G703 -- operator-configured mapping file
	f, err := os.OpenFile(filename, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer invalidateMappingCache(filename)
	defer func() {
		if cerr := f.Close(); cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()

	if _, err = f.WriteString(entry); err != nil {
		return err
	}
	if err = f.Sync(); err != nil {
		return err
	}
	err = syncDir(filepath.Dir(filename))
	return err
}

// RemoveProjectByPath removes the lines of the project mapped to path from both
// mapping files, and returns it. projectID is "" if path has no project, or if
// the lock could not be taken, or a file could not be read or restored (err
// then says so, and no line is removed). The project is resolved under the lock (D3): a
// file another process is rewriting reads as having no line.
func RemoveProjectByPath(path, projectsFile, projidFile, stateDir string) (projectID, projectName string, err error) {
	unlock, err := lockMappings(stateDir)
	if err != nil {
		return "", "", err
	}
	defer unlock()
	if err := recoverMappings(stateDir, projectsFile, projidFile); err != nil {
		return "", "", err
	}

	projectID, projectName, err = projectOfPath(path, projectsFile, projidFile)
	if err != nil || projectID == "" {
		return "", "", err
	}

	if err := removeLineFromFile(projectsFile, projectID+":", stateDir); err != nil {
		return projectID, projectName, fmt.Errorf("remove project id %s from %s: %w", projectID, projectsFile, err)
	}
	if projectName != "" {
		// The name stays unless the path line is gone for good: a restore
		// would otherwise bring back a path without a name (RetireProjects).
		err := unretired(projectsFile, stateDir)
		if err == nil {
			err = removeLineFromFile(projidFile, projectName+":", stateDir)
		}
		if err != nil {
			return projectID, projectName, fmt.Errorf("remove project name %s from %s: %w", projectName, projidFile, err)
		}
	}
	return projectID, projectName, nil
}

// projectOfPath returns the project mapped to path, "" if there is none. A
// missing file has no lines. The first matching line wins in both files.
func projectOfPath(path, projectsFile, projidFile string) (projectID, projectName string, err error) {
	// #nosec G304 G703 -- operator-configured mapping file
	projectsData, err := os.ReadFile(projectsFile)
	if err != nil && !os.IsNotExist(err) {
		return "", "", err
	}

	ForEachMappingLine(projectsData, func(id, p string) bool {
		if p == path {
			projectID = id
			return false
		}
		return true
	})

	if projectID == "" {
		return "", "", nil
	}

	// #nosec G304 G703 -- operator-configured mapping file
	projidData, err := os.ReadFile(projidFile)
	if err != nil && !os.IsNotExist(err) {
		return "", "", err
	}
	ForEachMappingLine(projidData, func(name, id string) bool {
		if id == projectID {
			projectName = name
			return false
		}
		return true
	})
	return projectID, projectName, nil
}

// removeLineFromFile removes lines starting with prefix from a file.
//
// The target file (/etc/projects or /etc/projid) is bind-mounted as an
// individual host file, so it cannot be replaced via the usual
// temp-file-plus-rename pattern — rename onto a mount point fails with
// EBUSY, and even a successful rename elsewhere would only replace the
// mount inside the container, decoupling the agent from the file the quota
// tools actually read. The rewrite therefore has to happen in place, which
// opens a real (if small) window where a crash mid-write leaves a truncated
// or partial file. To make that recoverable rather than eliminating it
// (which in-place rewriting cannot do), the pre-rewrite contents are first
// saved as <name>.pending under stateDir — fsynced before the rewrite starts —
// from which the next write or start restores (recoverUnlocked).
//
// D4: <name>.pending exists from before the truncate until the rewrite is
// synced and it has been renamed to <name>.prev. While it exists the rewrite
// is unfinished and the file is restored from it, whatever the file looks
// like. Reason: content cannot tell; a rewrite or restore cut after any ':'
// looks well-formed. .pending is renamed into place, so it is complete or
// absent (saveBackup). .prev is the content before the last finished rewrite,
// which nothing restores by itself. On a full disk .prev is given up to make
// room; if the backup still does not fit, the removal is refused before the
// file is touched, because a rewrite cut there would lose every line, and .prev
// is then gone. The state directory is synced before a restore truncates the
// file, so that the .pending it works from outlives it, and before a line is
// added, so that a .pending retired by a writer killed before its own sync does
// not come back over that line. A file system without directory fsync (EINVAL,
// ENOTSUP, ENOSYS) is warned about once and passed over, as refusing would stop
// the start for good. If a restore or the retiring after it fails, nothing more
// is written: a later restore would drop what had been added in between. Only
// "no such file" and "not a directory" mean there is no .pending; a directory
// that cannot be searched may hold one.
//
// <name>.bak is only an earlier release's sidecar, which stayed after a
// finished rewrite (#359), so only there is the content consulted, and only
// at start (adoptEarlierBackup).
//
// Cost: a crash between the sync and the rename brings the removed lines back,
// and they show up as orphans again. If the sync after the rename fails, which
// only warns, or the file system cannot sync a directory, a power loss may
// bring .pending back after later writes, and restoring it drops the lines
// added since (a later successful sync proves nothing about the failed one). On
// such a file system a power loss during a rewrite can also take .pending with
// it and leave a truncated file without a backup. Hand edits made while a
// .pending exists are overwritten by the restore. After a rollback an earlier
// release ignores .pending: start this release once more first, or copy it by
// hand, or a later start restores it over what the earlier release wrote. A
// .bak next to an emptied or malformed file is restored once, dropping lines
// added since. Without a usable lock (D3), a writer can take another's rewrite
// in progress for an unfinished one. Escape hatch: copy .prev over the file in
// place (no mv: the file is a bind mount); it holds mapping lines only, without
// those added since that rewrite.
//
// stateDir must be a host-backed directory, not a directory that lives
// inside a bind-mounted individual file's own mount (e.g. the container's
// /etc when only /etc/projects and /etc/projid are bind-mounted into it) —
// otherwise the sidecar is written to the container's ephemeral layer and
// is gone on the next restart, exactly when recovery is needed. Only a lack of
// space for the backup refuses the rewrite (D4). If stateDir is empty there is
// no backup; if it can't be created or written for another reason, this logs a
// warning and proceeds with the rewrite anyway.
//
// The caller holds the mapping lock (D3), which also keeps the sidecar shared
// by two processes to one writer at a time.
func removeLineFromFile(filename, prefix, stateDir string) error {
	// Writers restore first, so this one is from a removal just made.
	if err := unretired(filename, stateDir); err != nil {
		return err
	}
	data, err := os.ReadFile(filename)
	if err != nil {
		return err
	}

	made := false // only a backup made here is retired
	if backupPath := sidecarPath(filename, stateDir); backupPath != "" {
		bErr := os.MkdirAll(stateDir, 0755)
		if bErr == nil {
			made, bErr = saveBackup(backupPath, data)
			if noSpace(bErr) {
				previous := previousPath(filename, stateDir)
				slog.Warn("No space for the recovery backup; removing the previous copy and retrying",
					"previousCopy", previous, "error", bErr)
				_ = os.Remove(previous)
				made, bErr = saveBackup(backupPath, data)
			}
		}
		switch {
		case noSpace(bErr):
			return fmt.Errorf("nothing was removed from %s: no space for its recovery backup in state directory %s, free space there and try again: %w",
				filename, stateDir, bErr)
		case bErr != nil:
			slog.Warn("Failed to write recovery backup; proceeding without one",
				"backup", backupPath, "error", bErr)
		}
	}

	beforeRewriteForTest()

	var newLines []string
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, prefix) {
			newLines = append(newLines, line)
		}
	}

	if err := writeFileSynced(filename, []byte(strings.Join(newLines, "\n")), 0644); err != nil {
		return err
	}
	if pending := sidecarPath(filename, stateDir); made {
		if err := retireBackup(pending, previousPath(filename, stateDir)); err != nil {
			slog.Warn("Removed, but the backup cannot be retired: the next write or start restores it, and writes are refused until the state directory works",
				"file", filename, "backup", pending, "error", err)
		}
	}
	return nil
}

func noSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// unretired fails while filename has a .pending that a removal could not retire.
func unretired(filename, stateDir string) error {
	pending := sidecarPath(filename, stateDir)
	if pending == "" {
		return nil
	}
	_, err := os.Lstat(pending)
	switch {
	case absent(err):
		return nil
	case err != nil:
		return fmt.Errorf("%w: cannot tell whether %s exists: %w", ErrRestoreFailed, pending, err)
	}
	return fmt.Errorf("%w: %s is still there; nothing more is written until the next write or start can retire it",
		ErrRestoreFailed, pending)
}

// absent reports an Lstat error that means there is no such file (D4).
func absent(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// saveBackup writes data to backupPath by way of a temporary file that recovery
// never reads, so a failed or interrupted write leaves no partial backup. made
// reports that backupPath is in place, which it can be despite an error.
func saveBackup(backupPath string, data []byte) (made bool, err error) {
	tmp := backupPath + ".tmp"
	err = backupWriteFaultForTest(tmp)
	if err == nil {
		err = writeContentSynced(tmp, data, 0644) // syncRenamed below covers the directory
	}
	if err == nil {
		err = os.Rename(tmp, backupPath)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return false, err
	}
	return true, syncRenamed(filepath.Dir(backupPath))
}

// syncRenamed makes a rename or removal of a sidecar in dir durable.
func syncRenamed(dir string) error {
	// #nosec G304 G703 -- operator-configured state directory
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(syncOpened(d), d.Close())
}

// syncOpened is syncRenamed on a directory that is already open.
func syncOpened(d *os.File) error {
	err := renameSyncForTest(d.Name())
	if err == nil {
		err = d.Sync()
	}
	return unlessUnsyncable(d.Name(), err)
}

// unlessUnsyncable drops the error of a state directory whose file system has
// no directory fsync, with one warning (D4). Other errors stand.
func unlessUnsyncable(stateDir string, err error) error {
	for _, target := range []error{syscall.EINVAL, syscall.ENOTSUP, syscall.EOPNOTSUPP, syscall.ENOSYS} {
		if errors.Is(err, target) {
			warnUnsyncableOnce.Do(func() {
				slog.Warn("The state directory cannot be synced; going on, but a power loss may undo the latest changes to its backups",
					"stateDir", stateDir, "error", err)
			})
			return nil
		}
	}
	return err
}

// retireBackup renames backup to previous, or removes it if that fails: left
// in place it would be restored again (D4). An error means it is still there.
func retireBackup(backup, previous string) error {
	// Opened first: afterwards there may be no descriptor left to sync with.
	// #nosec G304 G703 -- operator-configured state directory
	dir, err := os.Open(filepath.Dir(backup))
	if err != nil {
		if _, lErr := os.Lstat(backup); absent(lErr) {
			return nil
		}
		return err
	}
	defer func() { _ = dir.Close() }()
	if err := os.Rename(backup, previous); err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		if rmErr := os.Remove(backup); rmErr != nil {
			return errors.Join(err, rmErr)
		}
		slog.Warn("Cannot keep a previous copy; removed the backup instead", "previousCopy", previous, "error", err)
	}
	if err := syncOpened(dir); err != nil {
		slog.Warn("Failed to sync the state directory; a power loss may bring the backup back, and restoring it would drop lines added since",
			"backup", backup, "error", err)
	}
	return nil
}

// The sidecars of a mapping file (D4). Each is a single fixed name that gets
// overwritten, so they never accumulate across repeated operations.
const (
	pendingSuffix       = ".pending" // of a rewrite in progress
	previousSuffix      = ".prev"    // the content before the last finished one
	earlierBackupSuffix = ".bak"     // an earlier release's
)

// sidecarPath returns the .pending path for filename under stateDir, or "" if
// stateDir is empty — the signal used throughout this file to mean "no
// recovery backup available," so the sidecar degrades gracefully instead of
// failing the caller's real operation.
func sidecarPath(filename, stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, filepath.Base(filename)+pendingSuffix)
}

// previousPath is where retireBackup puts the sidecar of filename.
func previousPath(filename, stateDir string) string {
	return filepath.Join(stateDir, filepath.Base(filename)+previousSuffix)
}

// writeFileSynced truncates (or creates) filename, writes data, and fsyncs
// both the file and its containing directory before returning, so a nil
// error means the bytes are durable rather than merely cached.
func writeFileSynced(filename string, data []byte, perm os.FileMode) error {
	if err := writeContentSynced(filename, data, perm); err != nil {
		return err
	}
	return syncDir(filepath.Dir(filename))
}

// writeContentSynced is writeFileSynced without the sync of the directory.
func writeContentSynced(filename string, data []byte, perm os.FileMode) (err error) {
	// #nosec G703 -- a mapping file or its sidecar, both operator-configured
	f, err := os.OpenFile(filename, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	defer invalidateMappingCache(filename)
	defer func() {
		if cerr := f.Close(); cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()

	if _, err = f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}

// syncDir fsyncs a directory so that entries created or replaced within it
// (a new file, a rewritten file's data) survive a crash rather than only
// existing in the page cache. Linux-only, which matches this agent's
// privileged, host-node-only design.
func syncDir(dir string) (err error) {
	// #nosec G703 -- operator-configured state directory
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer func() {
		if cerr := d.Close(); cerr != nil {
			err = errors.Join(err, cerr)
		}
	}()

	err = d.Sync()
	return err
}

// isWellFormedProjectFile reports whether every non-blank, non-comment line
// in data contains a ":" separator, matching the projects/projid line
// format. A line that fails this is treated as evidence of a corrupt,
// partially-written file.
func isWellFormedProjectFile(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if !strings.Contains(line, ":") {
			return false
		}
	}
	return true
}

// WellFormedProjectFile reports whether every entry line of a projects or
// projid file has its ':' separator, as recovery at start requires.
func WellFormedProjectFile(data []byte) bool { return isWellFormedProjectFile(data) }

// RecoverProjectFile restores filename from the backup of an unfinished
// rewrite under stateDir (recoverUnlocked), after taking over an earlier
// release's backup, and reports a malformed file left as it is. The agent
// calls it at start, before anything else reads these files.
func RecoverProjectFile(filename, stateDir string) error {
	if stateDir == "" {
		return nil
	}

	// Before reading: another process's rewrite leaves the file empty for a
	// moment, which is not corruption.
	unlock, err := lockMappings(stateDir)
	if err != nil {
		return err
	}
	defer unlock()

	if err := adoptEarlierBackup(filename, stateDir); err != nil {
		return err
	}
	restored, err := recoverUnlocked(filename, stateDir)
	if err != nil || restored {
		return err
	}

	data, err := os.ReadFile(filename)
	if err != nil {
		if os.IsNotExist(err) {
			// No target file yet: a fresh install, not corruption.
			return nil
		}
		return err
	}
	if !isWellFormedProjectFile(data) {
		attrs := []any{"file", filename}
		if _, err := os.Stat(previousPath(filename, stateDir)); err == nil {
			attrs = append(attrs, "previousCopy", previousPath(filename, stateDir))
		}
		slog.Error("Corrupt project file and no backup of an unfinished rewrite, leaving it unchanged", attrs...)
	}
	return nil
}

// adoptEarlierBackup handles the .bak an earlier release left, which may be of
// an interrupted rewrite or of a finished one (D4): next to an empty or
// malformed file it becomes .pending, so that even a cut restore of it is
// repeated; next to a well-formed file it becomes .prev. A .pending is newer
// and wins: the .bak is set aside as .bak.old (or .bak.old.N), which nothing
// reads, as a later start could otherwise restore it over a finished removal.
// The caller holds the mapping lock.
func adoptEarlierBackup(filename, stateDir string) error {
	earlier := filepath.Join(stateDir, filepath.Base(filename)+earlierBackupSuffix)
	fi, err := os.Lstat(earlier)
	if absent(err) {
		return nil
	}
	if err != nil {
		// It matters only if the file needs it.
		data, rErr := os.ReadFile(filename) // #nosec G304 G703 -- operator-configured mapping file
		if rErr != nil && !os.IsNotExist(rErr) {
			return rErr
		}
		if rErr == nil && (len(data) == 0 || !isWellFormedProjectFile(data)) {
			return fmt.Errorf("%w: %s is empty or corrupt and %s cannot be examined: %w",
				ErrRestoreFailed, filename, earlier, err)
		}
		slog.Warn("Cannot examine an earlier release's backup", "backup", earlier, "error", err)
		return nil
	}
	if !fi.Mode().IsRegular() || fi.Size() == 0 {
		return nil
	}
	pending := sidecarPath(filename, stateDir)
	switch _, err := os.Lstat(pending); {
	case err == nil:
		setAsideEarlierBackup(earlier)
		return nil
	case !absent(err):
		return fmt.Errorf("%w: cannot tell whether %s exists: %w", ErrRestoreFailed, pending, err)
	}

	// #nosec G304 G703 -- operator-configured mapping file
	data, err := os.ReadFile(filename)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if len(data) != 0 && isWellFormedProjectFile(data) {
		previous := previousPath(filename, stateDir)
		if err := retireBackup(earlier, previous); err != nil {
			slog.Warn("Failed to retire an earlier release's backup", "backup", earlier, "error", err)
		} else {
			slog.Info("Kept an earlier release's backup as the previous copy", "file", filename, "previousCopy", previous)
		}
		return nil
	}

	err = os.Rename(earlier, pending)
	if err == nil {
		// Durable before the restore starts, or a crash loses the marker.
		err = syncRenamed(stateDir)
	}
	if err != nil {
		return fmt.Errorf("%w: %s is empty or corrupt and %s cannot be taken over: %w",
			ErrRestoreFailed, filename, earlier, err)
	}
	return nil
}

// maxSetAside is how many names setAsideEarlierBackup tries: .bak.old, then
// .bak.old.1 and on.
const maxSetAside = 100

// setAsideEarlierBackup renames a .bak that a .pending supersedes to the first
// free name, so that nothing is overwritten. The caller holds the mapping lock,
// so nothing takes the name in between.
func setAsideEarlierBackup(earlier string) {
	for i := range maxSetAside {
		old := earlier + ".old"
		if i > 0 {
			old += "." + strconv.Itoa(i)
		}
		_, err := os.Lstat(old)
		if err == nil {
			continue
		}
		if absent(err) {
			err = os.Rename(earlier, old)
		}
		if err != nil {
			slog.Warn("Failed to set aside an earlier release's backup", "backup", earlier, "setAside", old, "error", err)
			return
		}
		slog.Warn("Set aside an earlier release's backup, a newer one is restored instead", "backup", earlier, "setAside", old)
		return
	}
	slog.Warn("Leaving an earlier release's backup in place, too many are already set aside; move or delete them",
		"backup", earlier, "setAside", earlier+".old*")
}

// recoverMappings runs recoverUnlocked on each file, as every writer does
// before its first read (D4). The caller holds the mapping lock.
func recoverMappings(stateDir string, filenames ...string) error {
	for _, filename := range filenames {
		if _, err := recoverUnlocked(filename, stateDir); err != nil {
			return err
		}
	}
	return nil
}

// recoverUnlocked restores filename from its .pending, whatever filename
// holds, and retires it (D4). A missing filename was deleted by someone and is
// not recreated. The caller holds the mapping lock.
func recoverUnlocked(filename, stateDir string) (restored bool, err error) {
	pending := sidecarPath(filename, stateDir)
	if pending == "" {
		return false, nil
	}
	failed := func(err error) (bool, error) {
		return false, fmt.Errorf("%w: %s from %s: %w", ErrRestoreFailed, filename, pending, err)
	}

	// The backup first: without one, this is all a write costs.
	var backup []byte
	readErr := backupReadFaultForTest(pending)
	if readErr == nil {
		backup, readErr = os.ReadFile(pending) // #nosec G304 -- a fixed name in the state directory
	}
	switch {
	case errors.Is(readErr, os.ErrNotExist):
		return false, nil
	// Unlike a missing backup, this one may be there next time.
	case errors.Is(readErr, syscall.EMFILE), errors.Is(readErr, syscall.ENFILE):
		return false, readErr
	case readErr != nil:
		// An unusable state directory fails here too, and holds no backup.
		if _, err := os.Lstat(pending); absent(err) {
			return false, nil
		}
		return failed(readErr)
	}

	previous := previousPath(filename, stateDir)
	// #nosec G703 -- operator-configured mapping file
	if _, err := os.Stat(filename); os.IsNotExist(err) {
		slog.Warn("Mapping file is gone, not recreating it; retiring the backup of its unfinished rewrite",
			"file", filename, "backup", pending)
		if err := retireBackup(pending, previous); err != nil {
			return failed(err)
		}
		return false, nil
	}

	slog.Error("Unfinished rewrite of a project file, restoring from backup", "file", filename, "backup", pending)
	restore := func() error {
		if err := restoreFaultForTest(); err != nil {
			return err
		}
		return writeFileSynced(filename, backup, 0644)
	}
	// The rename that made .pending may not be on disk, and the restore truncates.
	if err := syncRenamed(stateDir); err != nil {
		return failed(err)
	}
	err = restore()
	if noSpace(err) {
		// The previous copy is replaced by this backup below anyway.
		_ = os.Remove(previous)
		err = restore()
	}
	if err == nil {
		err = retireBackup(pending, previous)
	}
	if err != nil {
		return failed(err)
	}
	return true, nil
}

// ForEachMappingLine calls visit for every "key:value" line of data, the
// on-disk format shared by /etc/projects (id:path) and /etc/projid
// (name:id): blank lines and lines starting with '#' are skipped, a line
// with no ':' is ignored, and the value is everything after the FIRST
// ':' (paths may contain colons). visit returning false stops the scan.
func ForEachMappingLine(data []byte, visit func(key, value string) bool) {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		if !visit(parts[0], parts[1]) {
			return
		}
	}
}

// ReadProjectsFile reads the projects file and returns projectID -> path mapping.
// It serves from a stat-validated cache when the file is unchanged on disk.
func ReadProjectsFile(filename string) (map[string]string, error) {
	colonMap, _, err := loadMapping(filename)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]string), nil
		}
		return nil, err
	}
	return colonMap, nil
}

// ReadProjidFile reads the projid file and returns projectID -> projectName mapping.
// It serves from a stat-validated cache when the file is unchanged on disk.
func ReadProjidFile(filename string) (map[string]string, error) {
	_, invertedMap, err := loadMapping(filename)
	if err != nil {
		if os.IsNotExist(err) {
			return make(map[string]string), nil
		}
		return nil, err
	}
	return invertedMap, nil
}

// CheckProjectFileConsistency reports every project ID present in only one
// of projectsFile/projidFile. AddProject's pre-write validation stops new
// half-applied entries going forward, but it cannot retroactively fix a
// mismatch that already exists on disk — from files predating this check,
// a manual edit, or a rewrite that crashed outside AddProject's own
// self-healing window. This is read-only: it reports, it does not repair,
// so callers decide whether surfacing (rather than guessing) is the right
// response for host quota metadata. The returned messages are sorted for
// deterministic logging/test output.
func CheckProjectFileConsistency(projectsFile, projidFile string) ([]string, error) {
	projectsByID, err := ReadProjectsFile(projectsFile) // id -> path
	if err != nil {
		return nil, err
	}
	projidByID, err := ReadProjidFile(projidFile) // id -> name
	if err != nil {
		return nil, err
	}

	var mismatches []string
	for id, path := range projectsByID {
		if _, ok := projidByID[id]; !ok {
			mismatches = append(mismatches, fmt.Sprintf(
				"project id %s has path %q in %s but no matching name in %s", id, path, projectsFile, projidFile))
		}
	}
	for id, name := range projidByID {
		if _, ok := projectsByID[id]; !ok {
			mismatches = append(mismatches, fmt.Sprintf(
				"project id %s has name %q in %s but no matching path in %s", id, name, projidFile, projectsFile))
		}
	}

	sort.Strings(mismatches)
	return mismatches, nil
}

// RemoveQuotaByID removes quota for a project ID
func RemoveQuotaByID(basePath, fsType, projectID string) error {
	if err := validateQuotaArg("basePath", basePath); err != nil {
		return err
	}
	if err := validateQuotaArg("projectID", projectID); err != nil {
		return err
	}

	switch fsType {
	case FSTypeXFS:
		// Set hard block limit to 0 (unlimited), effectively removing the quota
		if output, err := defaultRunner.Run("xfs_quota", "-x", "-c",
			fmt.Sprintf("limit -p bhard=0 %s", projectID),
			basePath); err != nil {
			return fmt.Errorf("failed to remove XFS quota for project %s: %w, output: %s", projectID, err, string(output))
		}
		return nil
	case FSTypeExt4:
		// Remove ext4 project quota by setting all limits to 0
		if output, err := defaultRunner.Run("setquota", "-P", projectID, "0", "0", "0", "0", basePath); err != nil {
			return fmt.Errorf("failed to remove ext4 quota for project %s: %w, output: %s", projectID, err, string(output))
		}
		return nil
	default:
		return fmt.Errorf("unsupported filesystem: %s", fsType)
	}
}
