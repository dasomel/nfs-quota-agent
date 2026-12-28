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

package status

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode"

	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// GetDirUsages returns usage information for all directories with quotas.
// projectsFile/projidFile must be the same paths the agent applying quotas
// is actually configured with (a.ProjectsFile()/a.ProjidFile()) -- pass the
// literal "/etc/projects"/"/etc/projid" only from a genuinely standalone
// caller with no agent instance to read the real configured paths from
// (the `nfs-quota-agent status` CLI path). Passing the standard-path
// literals from a caller that does have an agent in scope silently shows
// empty/wrong usage under a non-default --projects-file/--projid-file --
// exactly the gap this parameterization exists to close.
func GetDirUsages(basePath, fsType, projectsFile, projidFile string) ([]DirUsage, error) {
	usages, _, err := ReadDirUsages(basePath, fsType, projectsFile, projidFile)
	return usages, err
}

// Why the limits could not be read, as LimitsError.Cause.
const (
	CauseReport     = "report_failed"
	CauseDenied     = "report_denied" // the tool exited 0 and reported an error
	CauseMapping    = "mapping_unreadable"
	CauseFilesystem = "filesystem_unknown"
	// The report has no rows and the kernel enforces no project quota.
	CauseNotEnforced = "not_enforced"
	// The mapping files record the limits of these directories under another path.
	CausePathMismatch = "path_mismatch"
)

// LimitsError says why no limit could be read.
type LimitsError struct {
	Cause string
	Err   error
	// Partial says some limits are known all the same: only projid is
	// unreadable, and they could be placed through the projects file.
	Partial bool
}

// maxDetail bounds what Detail returns, in characters.
const maxDetail = 200

// SetDetectError puts why the filesystem was not detected, which the caller of
// ReadDirUsages has, in place of the bare statement that it was not.
func (e *LimitsError) SetDetectError(err error) {
	if e != nil && err != nil && e.Cause == CauseFilesystem {
		e.Err = err
	}
}

// Detail is the first line of the error without its control characters, cut
// short: a command's whole output does not belong in a notice, nor its colour
// codes and carriage returns in a log or a page.
func (e *LimitsError) Detail() string {
	line, _, _ := strings.Cut(strings.TrimSpace(e.Err.Error()), "\n")
	line = strings.Map(func(r rune) rune {
		switch {
		case r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		}
		return r
	}, line)
	if r := []rune(line); len(r) > maxDetail {
		return string(r[:maxDetail]) + "..."
	}
	return line
}

func (e *LimitsError) Error() string {
	what := "quota report failed"
	switch e.Cause {
	case CauseDenied:
		what = "the quota tool reported an error"
	case CauseMapping:
		what = "quota mapping file unreadable"
	case CauseFilesystem:
		what = "filesystem not detected or unsupported"
	case CauseNotEnforced:
		what = "the filesystem does not enforce project quotas"
	case CausePathMismatch:
		what = "the quota limits are recorded for another path"
	}
	return what + ", limits are missing: " + e.Detail()
}

// mappingErrors reports a projects or projid file that is there and cannot be
// read. The report functions drop that error and resolve no project, which
// looks like "no limits". It asks the readers that take a missing file (no
// project yet) as empty; the strict report functions do not.
func mappingErrors(projectsFile, projidFile string) (projects, projid error) {
	if _, err := quota.ReadProjectsFile(projectsFile); err != nil {
		projects = fmt.Errorf("read projects file %q: %w", projectsFile, err)
	}
	if _, err := quota.ReadProjidFile(projidFile); err != nil {
		projid = fmt.Errorf("read projid file %q: %w", projidFile, err)
	}
	return projects, projid
}

// recordedRoot returns the path the limits were recorded under when none of
// them is under basePath and one belongs to a directory that is: its last one
// or two components ("pvc", "namespace/pvc") name a directory below basePath.
// Limits of other exports and stale entries of directories that are not here do
// not count, so an export without a project yet keeps reading "no quota".
func recordedRoot(basePath string, limits map[string]uint64) (string, bool) {
	var roots []string
	for path := range limits {
		if pvpath.Contains(basePath, path) {
			return "", false
		}
		root, rel, found := filepath.Clean(path), "", ""
		for range 2 {
			if !filepath.IsAbs(root) || root == filepath.Dir(root) {
				break
			}
			root, rel = filepath.Dir(root), filepath.Join(filepath.Base(root), rel)
			if info, err := os.Stat(filepath.Join(basePath, rel)); err == nil && info.IsDir() {
				found = root
			}
		}
		if found != "" {
			roots = append(roots, found)
		}
	}
	if len(roots) == 0 {
		return "", false
	}
	return slices.Min(roots), true
}

// volumeDirs is the directories the report, or the projects file in mapped,
// shows to be volumes, whose contents are their data and are not listed.
//
// D3 (#338): listing every directory to look for subdirectories cost time by
// the file, and showed a volume's own subdirectories as volumes. A directory
// with such a path anywhere below it holds volumes and is left out: a volume
// with a nested project or btrfs subvolume, with or without a limit, too. So is
// a btrfs subvolume without a limit: the report has every subvolume. Cost: what
// is inside a directory with a project of its own (with or without a limit) and
// no such path below it gets no row. Escape hatch: remove that directory's
// project (on btrfs, its limit), or give a directory below it one.
func volumeDirs(fsType string, quotaMap, usageMap, mapped map[string]uint64) map[string]bool {
	named := []map[string]uint64{quotaMap, usageMap, mapped}
	if fsType == "btrfs" {
		named = []map[string]uint64{quotaMap}
	}
	volumes := make(map[string]bool, len(quotaMap))
	for _, paths := range named {
		for path := range paths {
			volumes[path] = true
		}
	}
	for _, paths := range []map[string]uint64{quotaMap, usageMap, mapped} {
		for path := range paths {
			for dir := filepath.Dir(path); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
				delete(volumes, dir)
			}
		}
	}
	return volumes
}

// dirBatch is how many directory entries subDirectories holds at a time.
const dirBatch = 256

// subDirectories returns dir's subdirectories that are not hidden. It reads in
// batches and does not sort, so memory does not grow with the files in dir.
func subDirectories(dir string) ([]string, error) {
	f, err := os.Open(dir) // #nosec G304 -- a directory under the export, opened to list it
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()

	var subDirs []string
	for {
		entries, err := f.ReadDir(dirBatch)
		for _, entry := range entries {
			if entry.IsDir() && !strings.HasPrefix(entry.Name(), ".") {
				subDirs = append(subDirs, filepath.Join(dir, entry.Name()))
			}
		}
		if errors.Is(err, io.EOF) {
			return subDirs, nil
		}
		if err != nil {
			return nil, err
		}
	}
}

// ReadDirUsages is GetDirUsages that also says why the limits could not be
// read, nil when they were. A directory whose limit is not known is then marked
// LimitUnknown: all of them, unless the error is Partial.
func ReadDirUsages(basePath, fsType, projectsFile, projidFile string) (usages []DirUsage, unknown *LimitsError, err error) {

	// Get quota report based on filesystem type
	var reportErr, projectsErr, projidErr error
	quotaMap := make(map[string]uint64)
	usageMap := make(map[string]uint64)

	switch fsType {
	case "xfs":
		quotaMap, usageMap, reportErr = quota.GetXFSQuotaReportChecked(basePath, projectsFile, projidFile)
		projectsErr, projidErr = mappingErrors(projectsFile, projidFile)
	case "ext4":
		quotaMap, usageMap, reportErr = quota.GetExt4QuotaReportChecked(basePath, projectsFile, projidFile)
		projectsErr, projidErr = mappingErrors(projectsFile, projidFile)
	case "btrfs":
		quotaMap, usageMap, reportErr = quota.GetBtrfsQuotaReport(basePath)
	case "":
		unknown = &LimitsError{Cause: CauseFilesystem, Err: errors.New("filesystem not detected")}
	default:
		unknown = &LimitsError{Cause: CauseFilesystem, Err: fmt.Errorf("unsupported filesystem %q", fsType)}
	}
	var toolErr *quota.ToolError
	switch {
	case errors.As(reportErr, &toolErr):
		unknown = &LimitsError{Cause: CauseDenied, Err: reportErr}
	case reportErr != nil:
		unknown = &LimitsError{Cause: CauseReport, Err: reportErr}
	case projectsErr != nil:
		unknown = &LimitsError{Cause: CauseMapping, Err: projectsErr}
	case projidErr != nil:
		// Rows printed as "#<id>" were placed through the projects file.
		unknown = &LimitsError{Cause: CauseMapping, Err: projidErr, Partial: len(quotaMap) > 0}
	case (fsType == "xfs" || fsType == "ext4") && len(quotaMap) == 0 && len(usageMap) == 0:
		// D1 (#340): without project quota the report tool can print nothing
		// and exit 0, which reads as "no limits", so ask the kernel. Only its
		// "not enforced" answer counts: an enforced export with no project yet
		// has an empty report too, and a probe that could not decide must not
		// alert. Cost: one more command per read while no row is placed.
		// Escape hatch: drop this case; the agent's LimitsNotEnforced reason
		// and limits_enforced metric do not depend on it.
		if err := quota.CheckEnforcement(fsType, basePath); errors.Is(err, quota.ErrNotEnforced) {
			unknown = &LimitsError{Cause: CauseNotEnforced, Err: err}
		}
	default:
		// D2 (#340): the mapping files hold the paths the agent sees, so a
		// command run elsewhere (on the host, against the host path) places
		// every limit outside basePath and would read "no quota". Say so
		// rather than guess a mapping. Cost: one stat or two per placed limit
		// when none is under basePath. Escape hatch: run the command from
		// inside the agent pod; dropping this case restores "no quota".
		if root, ok := recordedRoot(basePath, quotaMap); ok {
			unknown = &LimitsError{Cause: CausePathMismatch, Err: fmt.Errorf(
				"the mapping files place them under %s, not under %s; run the command against that path or from inside the agent pod",
				root, basePath)}
		}
	}
	// Which directories are volumes is kept when their limits are not: the
	// report names them before it is dropped below, and without a report the
	// projects file still does.
	mapped := make(map[string]uint64)
	if unknown != nil && (fsType == "xfs" || fsType == "ext4") {
		// An unreadable file names none.
		projects, _ := quota.ReadProjectsFile(projectsFile)
		for _, path := range projects {
			mapped[path] = 0
		}
	}
	volumes := volumeDirs(fsType, quotaMap, usageMap, mapped)
	if unknown != nil && !unknown.Partial {
		// Continue without quota info
		quotaMap = make(map[string]uint64)
		usageMap = make(map[string]uint64)
	}

	// Collect all directories that have quotas from quotaMap
	quotaDirs := make(map[string]bool)
	for path := range quotaMap {
		quotaDirs[path] = true
	}

	// Also scan directories up to 2 levels deep to find all potential PVC dirs
	// This handles both flat (pvc-xxx) and nested (namespace/pvc-name) patterns
	entries, err := os.ReadDir(basePath)
	if err != nil {
		return nil, unknown, err
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		name := entry.Name()
		if strings.HasPrefix(name, ".") || name == "projects" || name == "projid" {
			continue
		}

		dirPath := filepath.Join(basePath, name)
		if volumes[dirPath] {
			quotaDirs[dirPath] = true
			continue
		}

		// A namespace directory's subdirectories are the rows; a directory
		// without any might be a flat PVC directory and is the row itself.
		subDirs, err := subDirectories(dirPath)
		if err != nil || len(subDirs) == 0 {
			quotaDirs[dirPath] = true
			continue
		}
		for _, subDirPath := range subDirs {
			quotaDirs[subDirPath] = true
		}
	}

	// Build usage list from all discovered directories
	for dirPath := range quotaDirs {
		// Skip if directory doesn't exist
		if _, err := os.Stat(dirPath); os.IsNotExist(err) {
			continue
		}

		// Get directory size
		var used uint64
		if u, ok := usageMap[dirPath]; ok {
			used = u
		} else {
			used = GetDirSize(dirPath)
		}

		du := DirUsage{
			Path: dirPath,
			Used: used,
		}

		// Get quota if available
		q, limited := quotaMap[dirPath]
		du.LimitUnknown = unknown != nil && !limited
		if limited {
			du.Quota = q
			if q > 0 {
				du.QuotaPct = float64(used) / float64(q) * 100
			}
		}

		usages = append(usages, du)
	}

	return usages, unknown, nil
}

// GetReportedUsage returns the fsType-specific quota report's usage map
// (path -> bytes used) exactly as the report command states it, with none
// of GetDirUsages' tolerance: a report failure is returned to the caller
// instead of being swallowed into an empty map, and there is no
// filepath.Walk apparent-size fallback for a path the report has no entry
// for. GetDirUsages' tolerance is correct for its own callers (metrics, the
// web UI: "show something rather than nothing"), but it makes "usage is
// truly zero" and "we couldn't find out" indistinguishable, which is
// exactly wrong for a caller that must fail closed on the latter -- see
// AGENTS.md's "High-risk paths" note on apply/verify comparison logic and the
// agent's ensureQuota shrink guard, the intended caller.
//
// Same basePath/projectsFile/projidFile caveats as GetDirUsages apply here.
func GetReportedUsage(basePath, fsType, projectsFile, projidFile string) (map[string]uint64, error) {
	switch fsType {
	case "xfs":
		_, usageMap, err := quota.GetXFSQuotaReportStrict(basePath, projectsFile, projidFile)
		return usageMap, err
	case "ext4":
		_, usageMap, err := quota.GetExt4QuotaReportStrict(basePath, projectsFile, projidFile)
		return usageMap, err
	case "btrfs":
		_, usageMap, err := quota.GetBtrfsQuotaReport(basePath)
		return usageMap, err
	default:
		return nil, fmt.Errorf("unsupported filesystem type: %s", fsType)
	}
}

// GetDirUsagesStrict is GetDirUsages' sibling for the shrink guard's
// brownfield snapshot ONLY (internal/agent's
// primeAppliedQuotasFromDiskOnce) -- no other caller should use it. Its
// discovery lists every directory, volumes too (no D3), and it is "strict" in
// two ways:
//
//  1. A quota-report failure is returned to the caller instead of being
//     swallowed into an empty quotaMap/usageMap -- see GetReportedUsage's
//     doc comment for why a caller that must fail closed on "we don't
//     know" can't tell that apart from "usage is genuinely zero" once the
//     error is discarded.
//  2. A path absent from usageMap falls back to GetDirAllocatedSize
//     (actual disk blocks, quota accounting's own unit) instead of
//     GetDirSize's apparent-size filepath.Walk -- see GetDirAllocatedSize's
//     doc comment (#94) for why apparent size is a biased proxy, in both
//     directions, for what a real backend charges.
//
// Same basePath/projectsFile/projidFile caveats as GetDirUsages apply here.
func GetDirUsagesStrict(basePath, fsType, projectsFile, projidFile string) ([]DirUsage, error) {
	var usages []DirUsage

	quotaMap := make(map[string]uint64)
	usageMap := make(map[string]uint64)
	var err error

	switch fsType {
	case "xfs":
		quotaMap, usageMap, err = quota.GetXFSQuotaReportStrict(basePath, projectsFile, projidFile)
	case "ext4":
		quotaMap, usageMap, err = quota.GetExt4QuotaReportStrict(basePath, projectsFile, projidFile)
	case "btrfs":
		quotaMap, usageMap, err = quota.GetBtrfsQuotaReport(basePath)
	}
	if err != nil {
		return nil, err
	}

	// Collect all directories that have quotas from quotaMap
	quotaDirs := make(map[string]bool)
	for path := range quotaMap {
		quotaDirs[path] = true
	}

	// Also scan directories up to 2 levels deep to find all potential PVC dirs
	// This handles both flat (pvc-xxx) and nested (namespace/pvc-name) patterns
	entries, err := os.ReadDir(basePath)
	if err != nil {
		return nil, err
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}

		name := entry.Name()
		if strings.HasPrefix(name, ".") || name == "projects" || name == "projid" {
			continue
		}

		dirPath := filepath.Join(basePath, name)

		// Check if this is a namespace directory (contains subdirectories)
		subEntries, err := os.ReadDir(dirPath)
		if err == nil {
			hasSubDirs := false
			for _, subEntry := range subEntries {
				if subEntry.IsDir() && !strings.HasPrefix(subEntry.Name(), ".") {
					hasSubDirs = true
					// Add nested directory
					subDirPath := filepath.Join(dirPath, subEntry.Name())
					quotaDirs[subDirPath] = true
				}
			}
			// If no subdirs, this might be a flat PVC directory
			if !hasSubDirs {
				quotaDirs[dirPath] = true
			}
		} else {
			quotaDirs[dirPath] = true
		}
	}

	// Build usage list from all discovered directories
	for dirPath := range quotaDirs {
		// Skip if directory doesn't exist
		if _, err := os.Stat(dirPath); os.IsNotExist(err) {
			continue
		}

		// Get directory usage: prefer the report's own number; fall back to
		// an allocated-size walk (not GetDirSize's apparent size) for a
		// path the report has no entry for -- see doc comment above.
		var used uint64
		if u, ok := usageMap[dirPath]; ok {
			used = u
		} else {
			used = GetDirAllocatedSize(dirPath)
		}

		du := DirUsage{
			Path: dirPath,
			Used: used,
		}

		// Get quota if available
		if q, ok := quotaMap[dirPath]; ok {
			du.Quota = q
			if q > 0 {
				du.QuotaPct = float64(used) / float64(q) * 100
			}
		}

		usages = append(usages, du)
	}

	return usages, nil
}

// GetDirSize calculates directory size recursively
func GetDirSize(path string) uint64 {
	var size uint64
	_ = filepath.Walk(path, func(_ string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if !info.IsDir() {
			size += uint64(info.Size())
		}
		return nil
	})
	return size
}
