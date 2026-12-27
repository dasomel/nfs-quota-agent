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
	"syscall"
)

// ErrProjectConflict indicates that a requested name/ID/path triple
// disagrees with what the projects or projid file already records for one
// of its keys. Callers can match it with errors.Is instead of parsing
// message strings.
var ErrProjectConflict = errors.New("project identity conflict")

// ErrRestoreFailed means a mapping file needs its backup restored and that did
// not work. Nothing may be written to the file until it does.
var ErrRestoreFailed = errors.New("could not restore a mapping file from its backup")

// Test seams of the backup: an error instead of writing or reading it, and the
// directory sync after a rename. Hooks rather than replaceable file functions,
// which widen gosec's taint analysis to every caller.
var (
	backupWriteFaultForTest = func(string) error { return nil }
	backupReadFaultForTest  = func(string) error { return nil }
	renameSyncForTest       = func(string) {}
)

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
	if err := appendToFile(projidFile, projidEntry, projectName); err != nil {
		return err
	}

	// Add to projects file: projectID:path
	projectsEntry := fmt.Sprintf("%d:%s\n", projectID, path)
	if err := appendToFile(projectsFile, projectsEntry, strconv.FormatUint(uint64(projectID), 10)); err != nil {
		return err
	}

	return nil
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
// The caller holds the mapping lock (D3).
func appendToFile(filename, entry, searchKey string) (err error) {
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

	var errs []error
	if err := removeLineFromFile(projectsFile, projectID+":", stateDir); err != nil {
		errs = append(errs, fmt.Errorf("remove project id %s from %s: %w", projectID, projectsFile, err))
	}
	if projectName != "" {
		if err := removeLineFromFile(projidFile, projectName+":", stateDir); err != nil {
			errs = append(errs, fmt.Errorf("remove project name %s from %s: %w", projectName, projidFile, err))
		}
	}
	return projectID, projectName, errors.Join(errs...)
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
// saved to a sidecar under stateDir — see sidecarPath — fsynced before the
// rewrite starts. RecoverProjectFile restores from it on the next startup
// if the rewrite didn't finish.
//
// D4: once the rewrite is synced, the sidecar is renamed from .bak to .prev
// (retireBackup). Reason: a .bak left beside a finished rewrite looked like an
// interrupted one, so the next start undid a removal that emptied the file, or
// replaced a file broken much later with an old copy (#359). So .bak means a
// rewrite that did not finish, and .prev is the content before the last
// finished one, which nothing restores by itself. Every writer restores from a
// .bak before it reads (recoverUnlocked), not only the next start: another
// writer may have been killed while this process kept running. .bak is renamed
// into place, so it is complete or absent (saveBackup). On a full disk .prev is
// given up to make room for .bak.
//
// Cost: a crash between the sync and the rename cannot be told from an
// interrupted rewrite, nor can a .bak an earlier release left next to an
// emptied or malformed file. It is restored once, which brings removed lines
// back and, for the earlier release's .bak, drops lines added since. A rewrite
// cut at a line boundary looks finished: its .bak becomes .prev with a warning.
// A finished removal of the last line is no longer restored even if the file is
// emptied by something else. Without a usable lock (D3), a writer can take
// another's rewrite in progress for an unfinished one. Escape hatch: copy .prev over the file in place
// (no mv: the file is a bind mount); it holds mapping lines only, without those
// added since that rewrite.
//
// stateDir must be a host-backed directory, not a directory that lives
// inside a bind-mounted individual file's own mount (e.g. the container's
// /etc when only /etc/projects and /etc/projid are bind-mounted into it) —
// otherwise the sidecar is written to the container's ephemeral layer and
// is gone on the next restart, exactly when recovery is needed. Losing the
// backup must never block the rewrite itself: if stateDir is empty, or the
// backup can't be created or written, this logs a warning and proceeds
// with the rewrite anyway.
//
// The caller holds the mapping lock (D3), which also keeps the sidecar shared
// by two processes to one writer at a time.
func removeLineFromFile(filename, prefix, stateDir string) error {
	data, err := os.ReadFile(filename)
	if err != nil {
		return err
	}

	if backupPath := sidecarPath(filename, stateDir); backupPath != "" {
		if mkErr := os.MkdirAll(stateDir, 0755); mkErr != nil {
			slog.Warn("Cannot create state directory; proceeding without a recovery backup",
				"stateDir", stateDir, "error", mkErr)
		} else {
			wErr := saveBackup(backupPath, data)
			if errors.Is(wErr, syscall.ENOSPC) || errors.Is(wErr, syscall.EDQUOT) {
				previous := previousPath(filename, stateDir)
				slog.Warn("No space for the recovery backup; removing the previous copy and retrying",
					"previousCopy", previous, "error", wErr)
				_ = os.Remove(previous)
				wErr = saveBackup(backupPath, data)
			}
			if wErr != nil {
				slog.Warn("Failed to write recovery backup; proceeding without one",
					"backup", backupPath, "error", wErr)
			}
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
	retireBackup(filename, stateDir)
	return nil
}

// saveBackup writes data to backupPath by way of a temporary file that recovery
// never reads, so a failed or interrupted write leaves no partial backup and an
// existing one untouched.
func saveBackup(backupPath string, data []byte) error {
	tmp := backupPath + ".tmp"
	err := backupWriteFaultForTest(tmp)
	if err == nil {
		err = writeFileSynced(tmp, data, 0644)
	}
	if err == nil {
		err = os.Rename(tmp, backupPath)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncRenamed(filepath.Dir(backupPath))
}

// syncRenamed makes a rename of the backup in dir durable.
func syncRenamed(dir string) error {
	renameSyncForTest(dir)
	return syncDir(dir)
}

// retireBackup renames filename's backup to the previous copy (D4). The caller
// holds the mapping lock and has synced filename. A failure only warns: the
// rewrite itself is done.
func retireBackup(filename, stateDir string) {
	backupPath := sidecarPath(filename, stateDir)
	if backupPath == "" {
		return
	}
	err := os.Rename(backupPath, previousPath(filename, stateDir))
	if os.IsNotExist(err) {
		return
	}
	if err == nil {
		err = syncRenamed(stateDir)
	}
	if err != nil {
		slog.Warn("Failed to retire the recovery backup; the next start may restore it",
			"backup", backupPath, "error", err)
	}
}

// backupSuffix names the sidecar of a rewrite in progress, previousSuffix the
// copy kept after it finished (D4). Each is a single fixed name that gets
// overwritten, so they never accumulate across repeated operations.
const (
	backupSuffix   = ".bak"
	previousSuffix = ".prev"
)

// sidecarPath returns the backup sidecar path for filename under stateDir,
// or "" if stateDir is empty — the signal used throughout this file to mean
// "no recovery backup available," so the sidecar degrades gracefully
// instead of failing the caller's real operation.
func sidecarPath(filename, stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, filepath.Base(filename)+backupSuffix)
}

// previousPath is where retireBackup puts the sidecar of filename.
func previousPath(filename, stateDir string) string {
	return filepath.Join(stateDir, filepath.Base(filename)+previousSuffix)
}

// writeFileSynced truncates (or creates) filename, writes data, and fsyncs
// both the file and its containing directory before returning, so a nil
// error means the bytes are durable rather than merely cached.
func writeFileSynced(filename string, data []byte, perm os.FileMode) (err error) {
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
	if err = f.Sync(); err != nil {
		return err
	}
	err = syncDir(filepath.Dir(filename))
	return err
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

// RecoverProjectFile restores filename from the backup sidecar of an
// unfinished removeLineFromFile rewrite under stateDir (recoverUnlocked), and
// reports a malformed file that has none. The agent calls it at start, before
// anything else reads these files.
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

// recoverUnlocked restores filename from its .bak when filename looks
// truncated or corrupt: zero-length, or containing a line that fails to parse
// as "key:value". A .bak next to a well-formed file, or one just restored, is
// retired (D4). Nothing is done without a non-empty .bak or a filename, so a
// file that is legitimately empty on a fresh install — or a host where the
// state directory isn't available at all — is never clobbered. The caller
// holds the mapping lock.
func recoverUnlocked(filename, stateDir string) (restored bool, err error) {
	backupPath := sidecarPath(filename, stateDir)
	if backupPath == "" {
		return false, nil
	}

	// The backup first: without one, this is all a write costs.
	var backup []byte
	bakErr := backupReadFaultForTest(backupPath)
	if bakErr == nil {
		backup, bakErr = os.ReadFile(backupPath) // #nosec G304 -- a fixed name in the state directory
	}
	switch {
	case errors.Is(bakErr, os.ErrNotExist):
		return false, nil
	// Unlike a missing backup, this one may be there next time.
	case errors.Is(bakErr, syscall.EMFILE), errors.Is(bakErr, syscall.ENFILE):
		return false, bakErr
	case bakErr != nil:
		// An unusable state directory fails here too, and holds no backup.
		if _, err := os.Lstat(backupPath); err != nil {
			return false, nil
		}
	}

	// #nosec G304 G703 -- operator-configured mapping file
	data, err := os.ReadFile(filename)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}

	if len(data) != 0 && isWellFormedProjectFile(data) {
		// Left by an earlier release, or by a crash before or after the rewrite.
		if len(backup) > 0 {
			slog.Warn("Retiring a backup found beside a well-formed file; a rewrite may have been cut at a line boundary, compare the two",
				"file", filename, "previousCopy", previousPath(filename, stateDir))
			retireBackup(filename, stateDir)
		}
		return false, nil
	}

	if bakErr != nil {
		return false, fmt.Errorf("%w: %s is empty or corrupt and its backup cannot be read: %w",
			ErrRestoreFailed, filename, bakErr)
	}
	if len(backup) == 0 {
		return false, nil
	}

	slog.Error("Detected truncated/corrupt project file, restoring from backup",
		"file", filename, "backup", backupPath)
	if err := writeFileSynced(filename, backup, 0644); err != nil {
		return false, fmt.Errorf("%w: %s from %s: %w", ErrRestoreFailed, filename, backupPath, err)
	}
	retireBackup(filename, stateDir)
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
