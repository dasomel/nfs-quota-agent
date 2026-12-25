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
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/status"
	"github.com/dasomel/nfs-quota-agent/internal/ui"
	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// ErrOrphanProtected is returned by RemoveOrphan when the path cannot be
// shown to be safe to delete.
var ErrOrphanProtected = errors.New("refusing to remove orphan")

const orphanRecheckTimeout = 30 * time.Second

// livePaths holds every local path a PV's data could be at. Maps rather than a
// pairwise pvpath.Contains, because the suffixes multiply the set and every
// candidate is checked against it.
type livePaths struct {
	paths     map[string]bool
	ancestors map[string]bool // every path in paths and its parents
	// unknown is set when some PV's data cannot be located, which leaves no
	// directory provably safe to remove.
	unknown error
}

func (a *QuotaAgent) livePaths(pvs []v1.PersistentVolume) *livePaths {
	base := filepath.Clean(a.nfsBasePath)
	live := &livePaths{paths: make(map[string]bool), ancestors: make(map[string]bool)}
	for i := range pvs {
		pv := &pvs[i]
		nfsPaths, noShare := pvpath.MountPaths(pv)
		if noShare && pv.Spec.CSI.Driver == a.provisionerName {
			live.unknown = fmt.Errorf("PV %s: CSI volume has no share", pv.Name)
		}
		for _, nfsPath := range nfsPaths {
			nfsPath = filepath.Clean("/" + nfsPath)
			// "/" is separate because Contains cannot relate it to an empty
			// --nfs-server-path.
			if nfsPath == "/" || pvpath.Contains(nfsPath, a.nfsServerPath) || pvpath.Contains(nfsPath, base) {
				live.add(pv.Name, base, base)
			}
			// A matching --nfs-server-path prefix does not prove the mapping
			// (it may be too short, or match a sibling export), so any suffix
			// of the NFS path may be the part that lies under the base path.
			parts := strings.Split(strings.Trim(nfsPath, "/"), "/")
			for j := range parts {
				if suffix := filepath.Join(parts[j:]...); suffix != "" {
					live.add(pv.Name, base, filepath.Join(base, suffix))
				}
			}
		}
	}
	return live
}

func (l *livePaths) add(pvName, base, path string) {
	if l.paths[path] {
		return
	}
	l.paths[path] = true
	for dir := path; !l.ancestors[dir]; dir = filepath.Dir(dir) {
		l.ancestors[dir] = true
	}
	if err := checkNoSymlink(base, path); err != nil {
		l.unknown = fmt.Errorf("PV %s: %w", pvName, err)
	}
}

// covers reports whether dir is a live path or lies inside one.
func (l *livePaths) covers(dir string) bool {
	for {
		if l.paths[dir] {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return false
		}
		dir = parent
	}
}

// protects reports whether removing dir could remove live data: dir is a
// live path, contains one, or lies inside one.
func (l *livePaths) protects(dir string) bool {
	return l.unknown != nil || l.ancestors[dir] || l.covers(dir)
}

// checkNoSymlink fails unless every existing component of path below base is
// something other than a symlink. Links are not followed: the server, the
// client and this process can each resolve one differently. base itself may be
// a symlink.
func checkNoSymlink(base, path string) error {
	if path == base || !pvpath.Contains(base, path) {
		return nil
	}
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return err
	}

	current := base
	for _, name := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, name)
		info, err := os.Lstat(current)
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
			return nil
		case err != nil:
			return err
		case info.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s is a symlink", current)
		}
	}
	return nil
}

// trashPrefix names a directory set aside for deletion. Every scan skips names
// with a leading dot, so only sweepLeftovers looks at one again.
const trashPrefix = ".nqa-delete-"

// newTrashName and isTrashName are the one definition of a leftover's name:
// the prefix and a correlation ID. D13: the sweep takes nothing else, so a
// directory someone merely named alike is neither deleted nor audited. Every
// release that wrote leftovers used this format.
func newTrashName() string { return trashPrefix + newCorrelationID() }

func isTrashName(name string) bool {
	id, ok := strings.CutPrefix(name, trashPrefix)
	b, err := hex.DecodeString(id)
	return ok && err == nil && len(b) == correlationIDBytes && id == strings.ToLower(id)
}

// Test seams for the two filesystem steps of a removal.
var (
	removeTree   = removeInBase
	renameInRoot = (*os.Root).Rename
)

// removeInBase deletes path through base's os.Root, so that a parent swapped
// for a symlink after the checks cannot take the deletion outside base.
func removeInBase(base, path string) error {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.RemoveAll(rel)
}

// runAutoCleanup runs the automatic orphan cleanup loop
func (a *QuotaAgent) runAutoCleanup(ctx context.Context) {
	slog.Info("Starting auto-cleanup loop",
		"interval", a.cleanupInterval,
		"gracePeriod", a.orphanGracePeriod,
		"dryRun", a.cleanupDryRun,
	)

	ticker := time.NewTicker(a.cleanupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			a.cleanupOrphans(ctx)
		}
	}
}

// cleanupOrphans finds and removes orphaned directories
func (a *QuotaAgent) cleanupOrphans(ctx context.Context) {
	a.sweepLeftovers()
	orphans := a.findOrphans(ctx)
	if len(orphans) == 0 {
		slog.Debug("No orphaned directories found")
		return
	}

	slog.Info("Found orphaned directories", "count", len(orphans))

	cleaned := 0
	for _, orphan := range orphans {
		if !orphan.CanDelete {
			slog.Debug("Orphan still in grace period",
				"path", orphan.Path,
				"age", orphan.Age,
				"gracePeriod", a.orphanGracePeriod,
			)
			continue
		}

		if a.cleanupDryRun {
			slog.Info("[DRY-RUN] Would delete orphan",
				"path", orphan.Path,
				"size", orphan.SizeStr,
				"age", orphan.Age,
			)
		} else {
			if err := a.RemoveOrphan(orphan); err != nil {
				if errors.Is(err, ErrHAStandby) {
					slog.Debug("Skipping orphan removal: this instance is HA standby", "path", orphan.Path)
					continue
				}
				slog.Error("Failed to remove orphan",
					"path", orphan.Path,
					"error", err,
				)
			} else {
				slog.Info("Removed orphan directory",
					"path", orphan.Path,
					"size", orphan.SizeStr,
				)
				cleaned++

				if a.auditLogger != nil {
					a.auditLogger.LogCleanup(orphan.Path, orphan.DirName, 0, nil)
				}
			}
		}
	}

	if cleaned > 0 {
		slog.Info("Cleanup completed", "removed", cleaned, "total", len(orphans))
	}
}

// findOrphans finds directories without matching PVs
func (a *QuotaAgent) findOrphans(ctx context.Context) []ui.OrphanInfo {
	orphans, _ := a.ListOrphans(ctx) // the failure is logged there
	return orphans
}

// ListOrphans is findOrphans for a caller that must tell "no orphans" from "the
// scan failed".
func (a *QuotaAgent) ListOrphans(ctx context.Context) ([]ui.OrphanInfo, error) {
	var orphans []ui.OrphanInfo

	pvList, err := a.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		slog.Error("Failed to list PVs for orphan detection", "error", err)
		return orphans, fmt.Errorf("list PVs: %w", err)
	}

	live := a.livePaths(pvList.Items)
	if live.unknown != nil {
		slog.Warn("Cannot locate a PV's data; no orphans will be reported", "error", live.unknown)
	} else if live.covers(filepath.Clean(a.nfsBasePath)) {
		slog.Warn("A PV covers the whole base path; no orphans will be reported", "basePath", a.nfsBasePath)
	}

	entries, err := os.ReadDir(a.nfsBasePath)
	if err != nil {
		slog.Error("Failed to read base path", "error", err)
		return orphans, fmt.Errorf("read base path: %w", err)
	}

	a.orphanMu.Lock()
	defer a.orphanMu.Unlock()

	now := time.Now()
	var unread []string

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		name := entry.Name()
		// lost+found is a filesystem's own; what e2fsck or xfs_repair recovers
		// into it belongs to no PV yet. A filesystem mounted below the base path
		// has one too, and no Kubernetes object name can contain "+".
		if strings.HasPrefix(name, ".") || name == "projects" || name == "projid" || name == "lost+found" {
			continue
		}

		dirPath := filepath.Join(a.nfsBasePath, name)

		subEntries, err := os.ReadDir(dirPath)
		if err != nil {
			unread = append(unread, dirPath)
			continue
		}

		for _, subEntry := range subEntries {
			if !subEntry.IsDir() || strings.HasPrefix(subEntry.Name(), ".") || subEntry.Name() == "lost+found" {
				continue
			}

			subDirPath := filepath.Join(dirPath, subEntry.Name())
			if !live.protects(subDirPath) {
				orphan := a.trackOrphan(subDirPath, subEntry.Name(), now)
				if orphan != nil {
					orphans = append(orphans, *orphan)
				}
			}
		}

		if !live.protects(dirPath) {
			hasSubDirs := false
			for _, sub := range subEntries {
				if sub.IsDir() && !strings.HasPrefix(sub.Name(), ".") {
					hasSubDirs = true
					break
				}
			}
			if !hasSubDirs {
				orphan := a.trackOrphan(dirPath, name, now)
				if orphan != nil {
					orphans = append(orphans, *orphan)
				}
			}
		}
	}

	// Forget everything this scan did not report, so that a directory which
	// reappears starts a new grace period.
	found := make(map[string]bool, len(orphans))
	for _, orphan := range orphans {
		found[orphan.Path] = true
	}
	for path := range a.orphanLastSeen {
		if !found[path] && !slices.ContainsFunc(unread, func(dir string) bool { return pvpath.Contains(dir, path) }) {
			delete(a.orphanLastSeen, path)
		}
	}

	return orphans, nil
}

// trackOrphan tracks when an orphan was first seen
func (a *QuotaAgent) trackOrphan(path, dirName string, now time.Time) *ui.OrphanInfo {
	firstSeen, exists := a.orphanLastSeen[path]
	if !exists {
		a.orphanLastSeen[path] = now
		firstSeen = now
	}

	age := now.Sub(firstSeen)
	size := status.GetDirSize(path)

	return &ui.OrphanInfo{
		Path:      path,
		DirName:   dirName,
		Size:      size,
		SizeStr:   util.FormatBytes(int64(size)),
		FirstSeen: firstSeen,
		Age:       util.FormatDuration(age),
		CanDelete: age >= a.orphanGracePeriod,
	}
}

// RemoveOrphan removes an orphaned directory. A failure is audited here; the
// caller audits success.
func (a *QuotaAgent) RemoveOrphan(orphan ui.OrphanInfo) (err error) {
	defer func() {
		// A standby instance refuses by design and attempts nothing.
		if err != nil && !errors.Is(err, ErrHAStandby) && a.auditLogger != nil {
			a.auditLogger.LogCleanup(orphan.Path, orphan.DirName, 0, err)
		}
	}()
	trash, err := a.detachOrphan(orphan.Path)
	if err != nil {
		return err
	}

	// The slow part, without the lock: nothing can apply to trash.
	if trash != "" {
		if err := removeTree(a.nfsBasePath, trash); err != nil {
			slog.Warn("Orphan set aside but not fully deleted; the next cleanup retries",
				"path", orphan.Path, "leftover", trash, "error", err)
			return fmt.Errorf("failed to remove directory: %w", err)
		}
	}

	return nil
}

// detachOrphan checks that path may be removed and takes it out of use, all
// under mu so that no PV can be applied to it in between: the directory is
// renamed out of the way and its mapping and cache entry are dropped. It
// returns what is left to delete.
func (a *QuotaAgent) detachOrphan(path string) (trash string, err error) {
	// Written after mu is released, see takeDeletedOwnerLocked.
	record := func() {}
	a.mu.Lock()
	defer func() {
		a.mu.Unlock()
		record()
	}()

	// Same HA standby gate as ensureQuota (agent.go). Orphan removal is
	// destructive filesystem mutation too, so a standby instance must not
	// perform it just because it happened to notice an orphan before the
	// active node did -- including when triggered manually via the web UI
	// (internal/ui/server.go also calls this), since an operator acting
	// against the wrong (standby) node's view of shared quota metadata is
	// exactly the split-brain risk this gate exists to prevent.
	if !a.HAActive() {
		return "", ErrHAStandby
	}

	if err := a.checkOrphanRemovable(path); err != nil {
		return "", err
	}

	trash = filepath.Join(filepath.Dir(path), newTrashName())
	switch err := renameBelowBase(a.nfsBasePath, path, trash); {
	case errors.Is(err, fs.ErrNotExist):
		trash = ""
	case errors.Is(err, syscall.EXDEV):
		// The parent carries another project, which forbids the rename: the
		// only case deleted in place, holding the lock.
		if err := removeTree(a.nfsBasePath, path); err != nil {
			return "", fmt.Errorf("failed to remove directory: %w", err)
		}
		trash = ""
	case err != nil:
		// A mount point, for one, must not have its contents deleted.
		return "", fmt.Errorf("failed to set directory aside for removal: %w", err)
	}

	if a.fsType != "" {
		// A failure here leaves a stale projects/projid entry rather than a
		// corrupted one (RemoveLineFromFile's own crash-recovery already
		// guards the file), so it does not block removing the directory --
		// but it must not vanish silently either, or nothing ever explains
		// why that path's project ID later gets rejected by
		// checkProjectIdentityConflict's path->id check when a new PV
		// claims the same path.
		id, name := a.projectOfPath(path)
		removeErr := a.removeProject(id, name)
		if removeErr != nil {
			slog.Error("Failed to remove project metadata for orphan; directory removal will still proceed",
				"path", path, "error", removeErr)
		}
		if id != "" && a.auditLogger != nil {
			n, _ := strconv.ParseUint(id, 10, 32) // 0, omitted, if not a number
			record = func() {
				a.auditLogger.LogQuotaDelete("", path, name, uint32(n), removeErr,
					audit.Removal{Reason: audit.ReasonOrphanRemoved, FSType: a.fsType})
			}
		}
	}

	// The quota this path had is gone, so appliedQuotas must forget it too.
	// ensureQuota returns early when appliedQuotas already records the
	// requested capacity for a path; leaving a stale entry here means a PV
	// that later lands on this same path is skipped and never gets a quota.
	delete(a.appliedQuotas, path)
	// Nor anything the start-up snapshot saw in it (#318).
	delete(a.priorEnforcedFromDisk, path)
	delete(a.priorUsageFromDisk, path)
	delete(a.priorUsageMeasuredAt, path)

	// The path is free from here on: a directory created there is a new one,
	// with a grace period of its own.
	a.orphanMu.Lock()
	delete(a.orphanLastSeen, path)
	a.orphanMu.Unlock()
	return trash, nil
}

// leftovers lists directories an interrupted removal set aside, at the two
// levels orphans are found on.
func (a *QuotaAgent) leftovers() []string {
	var found []string
	for _, pattern := range []string{trashPrefix + "*", filepath.Join("*", trashPrefix+"*")} {
		matches, err := fs.Glob(os.DirFS(a.nfsBasePath), pattern)
		if err != nil {
			continue
		}
		for _, match := range matches {
			path := filepath.Join(a.nfsBasePath, match)
			if !isTrashName(filepath.Base(path)) {
				continue
			}
			if info, err := os.Lstat(path); err == nil && info.IsDir() {
				found = append(found, path)
			}
		}
	}
	return found
}

// sweepLeftovers finishes interrupted removals.
func (a *QuotaAgent) sweepLeftovers() {
	if a.cleanupDryRun || !a.HAActive() {
		return
	}
	found := a.leftovers()
	a.forgetGoneLeftovers(found)
	for _, path := range found {
		a.mu.Lock()
		err := a.checkOrphanRemovable(path)
		a.mu.Unlock()
		// A refusal attempts nothing, so it is not audited: a PV's owner can
		// make such directories inside their volume.
		if err == nil {
			err = removeTree(a.nfsBasePath, path)
			a.recordSwept(path, err)
		}
		if err != nil {
			slog.Warn("Could not remove a directory left by an interrupted cleanup", "path", path, "error", err)
			continue
		}
		slog.Info("Removed a directory left by an interrupted cleanup", "path", path)
	}
}

// renameBelowBase renames through base's os.Root, like removeInBase.
func renameBelowBase(base, from, to string) error {
	relFrom, err := filepath.Rel(base, from)
	if err != nil {
		return err
	}
	relTo, err := filepath.Rel(base, to)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return renameInRoot(root, relFrom, relTo)
}

// checkOrphanRemovable re-lists PVs, because a scan's result can be stale by
// the time it is acted on. Any doubt refuses the removal.
func (a *QuotaAgent) checkOrphanRemovable(path string) error {
	if !pvpath.Contains(a.nfsBasePath, path) || filepath.Clean(path) == filepath.Clean(a.nfsBasePath) {
		return fmt.Errorf("%w: %s is not inside %s", ErrOrphanProtected, path, a.nfsBasePath)
	}

	ctx, cancel := context.WithTimeout(context.Background(), orphanRecheckTimeout)
	defer cancel()

	pvList, err := a.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("%w: list PVs for %s: %w", ErrOrphanProtected, path, err)
	}
	live := a.livePaths(pvList.Items)
	base, path := filepath.Clean(a.nfsBasePath), filepath.Clean(path)
	if err := errors.Join(live.unknown, checkNoSymlink(base, path)); err != nil {
		return fmt.Errorf("%w: %s: %w", ErrOrphanProtected, path, err)
	}
	if live.protects(path) {
		return fmt.Errorf("%w: %s is in use by a PV", ErrOrphanProtected, path)
	}
	return nil
}

// projectOfPath returns the project mapped to path, "" if there is none.
func (a *QuotaAgent) projectOfPath(path string) (projectID, projectName string) {
	projectsData, err := os.ReadFile(a.projectsFile)
	if err != nil {
		return "", ""
	}

	quota.ForEachMappingLine(projectsData, func(id, p string) bool {
		if p == path {
			projectID = id
			return false
		}
		return true
	})

	if projectID == "" {
		return "", ""
	}

	projidData, err := os.ReadFile(a.projidFile)
	if err == nil {
		quota.ForEachMappingLine(projidData, func(name, id string) bool {
			if id == projectID {
				projectName = name
				return false
			}
			return true
		})
	}
	return projectID, projectName
}

// removeQuotaForPath removes quota for a specific path
func (a *QuotaAgent) removeQuotaForPath(path string) error {
	return a.removeProject(a.projectOfPath(path))
}

// removeProject removes a project's lines from both mapping files.
func (a *QuotaAgent) removeProject(projectID, projectName string) error {
	if projectID == "" {
		return nil
	}

	var errs []error
	if err := quota.RemoveLineFromFile(a.projectsFile, projectID+":", a.stateDir); err != nil {
		errs = append(errs, fmt.Errorf("remove project id %s from %s: %w", projectID, a.projectsFile, err))
	}

	if projectName != "" {
		if err := quota.RemoveLineFromFile(a.projidFile, projectName+":", a.stateDir); err != nil {
			errs = append(errs, fmt.Errorf("remove project name %s from %s: %w", projectName, a.projidFile, err))
		}
	}

	return errors.Join(errs...)
}

// GetOrphans returns list of orphaned directories (for API)
func (a *QuotaAgent) GetOrphans(ctx context.Context) []ui.OrphanInfo {
	return a.findOrphans(ctx)
}
