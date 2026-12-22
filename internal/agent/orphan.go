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
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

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

// livePaths holds every local path a PV's data could be at, literally and with
// symlinks resolved. Maps rather than a pairwise pvpath.Contains, because the
// suffixes multiply the set and every candidate is checked against it.
type livePaths struct {
	paths     map[string]bool
	ancestors map[string]bool // every path in paths and its parents
	// unresolved is set when a live path's target is unknown, which leaves no
	// directory provably safe to remove.
	unresolved error
}

func (a *QuotaAgent) livePaths(pvs []v1.PersistentVolume) *livePaths {
	live := &livePaths{paths: make(map[string]bool), ancestors: make(map[string]bool)}
	for i := range pvs {
		nfsPath := a.getNFSPath(&pvs[i])
		if nfsPath == "" {
			continue
		}
		live.add(a.nfsPathToLocal(nfsPath))
		if pvpath.Contains(nfsPath, a.nfsServerPath) {
			live.add(a.nfsBasePath)
		}
		// A matching --nfs-server-path prefix does not prove the mapping (it
		// may be too short, or match a sibling export), so any suffix of the
		// NFS path may be the part that lies under the base path.
		parts := strings.Split(strings.Trim(filepath.Clean(nfsPath), "/"), "/")
		for j := range parts {
			if suffix := filepath.Join(parts[j:]...); suffix != "" {
				live.add(filepath.Join(a.nfsBasePath, suffix))
			}
		}
	}
	return live
}

func (l *livePaths) add(path string) {
	path = filepath.Clean(path)
	if l.paths[path] {
		return
	}
	l.insert(path)

	resolved, err := resolveSymlinks(path)
	if err != nil {
		l.unresolved = err
		return
	}
	l.insert(resolved)
}

func (l *livePaths) insert(path string) {
	l.paths[path] = true
	for !l.ancestors[path] {
		l.ancestors[path] = true
		path = filepath.Dir(path)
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
	if l.unresolved != nil {
		return true
	}
	dir = filepath.Clean(dir)
	resolved, err := resolveSymlinks(dir)
	if err != nil {
		return true
	}
	for _, d := range []string{dir, resolved} {
		if l.ancestors[d] || l.covers(d) {
			return true
		}
	}
	return false
}

// resolveSymlinks returns path itself when it does not exist.
func resolveSymlinks(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return path, nil
	}
	return resolved, err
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
	var orphans []ui.OrphanInfo

	pvList, err := a.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		slog.Error("Failed to list PVs for orphan detection", "error", err)
		return orphans
	}

	live := a.livePaths(pvList.Items)
	if live.unresolved != nil {
		slog.Warn("Cannot resolve a PV path; no orphans will be reported", "error", live.unresolved)
	} else if base, err := resolveSymlinks(filepath.Clean(a.nfsBasePath)); err == nil &&
		(live.covers(filepath.Clean(a.nfsBasePath)) || live.covers(base)) {
		slog.Warn("A PV covers the whole base path; no orphans will be reported", "basePath", a.nfsBasePath)
	}

	entries, err := os.ReadDir(a.nfsBasePath)
	if err != nil {
		slog.Error("Failed to read base path", "error", err)
		return orphans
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
		if strings.HasPrefix(name, ".") || name == "projects" || name == "projid" {
			continue
		}

		dirPath := filepath.Join(a.nfsBasePath, name)

		subEntries, err := os.ReadDir(dirPath)
		if err != nil {
			unread = append(unread, dirPath)
			continue
		}

		for _, subEntry := range subEntries {
			if !subEntry.IsDir() || strings.HasPrefix(subEntry.Name(), ".") {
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

	return orphans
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

// RemoveOrphan removes an orphaned directory
func (a *QuotaAgent) RemoveOrphan(orphan ui.OrphanInfo) error {
	// Same HA standby gate as ensureQuota (agent.go). Orphan removal is
	// destructive filesystem mutation too, so a standby instance must not
	// perform it just because it happened to notice an orphan before the
	// active node did -- including when triggered manually via the web UI
	// (internal/ui/server.go also calls this), since an operator acting
	// against the wrong (standby) node's view of shared quota metadata is
	// exactly the split-brain risk this gate exists to prevent.
	if !a.HAActive() {
		return ErrHAStandby
	}

	if err := a.checkOrphanRemovable(orphan.Path); err != nil {
		return err
	}

	if a.fsType != "" {
		// A failure here leaves a stale projects/projid entry rather than a
		// corrupted one (RemoveLineFromFile's own crash-recovery already
		// guards the file), so it does not block removing the directory --
		// but it must not vanish silently either, or nothing ever explains
		// why that path's project ID later gets rejected by
		// checkProjectIdentityConflict's path->id check when a new PV
		// claims the same path.
		if err := a.removeQuotaForPath(orphan.Path); err != nil {
			slog.Error("Failed to remove project metadata for orphan; directory removal will still proceed",
				"path", orphan.Path, "error", err)
		}
	}

	if err := os.RemoveAll(orphan.Path); err != nil {
		return fmt.Errorf("failed to remove directory: %w", err)
	}

	// The quota this path had is gone, so appliedQuotas must forget it too.
	// ensureQuota returns early when appliedQuotas already records the
	// requested capacity for a path; leaving a stale entry here means a PV
	// that later lands on this same path is skipped and never gets a quota.
	// One delete now drops the cached decision and PV name along with the
	// enforced bytes -- previously two separate deletes left a third map
	// (PV names) stale, an omission this single-entry cache closes by
	// construction.
	a.mu.Lock()
	delete(a.appliedQuotas, orphan.Path)
	a.mu.Unlock()

	a.orphanMu.Lock()
	delete(a.orphanLastSeen, orphan.Path)
	a.orphanMu.Unlock()

	return nil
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
	if a.livePaths(pvList.Items).protects(path) {
		return fmt.Errorf("%w: %s is in use by a PV", ErrOrphanProtected, path)
	}
	return nil
}

// removeQuotaForPath removes quota for a specific path
func (a *QuotaAgent) removeQuotaForPath(path string) error {
	projectsData, err := os.ReadFile(a.projectsFile)
	if err != nil {
		return nil
	}

	var projectID string
	var projectName string

	quota.ForEachMappingLine(projectsData, func(id, p string) bool {
		if p == path {
			projectID = id
			return false
		}
		return true
	})

	if projectID == "" {
		return nil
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
