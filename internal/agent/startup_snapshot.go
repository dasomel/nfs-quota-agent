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
	"log/slog"
	"os"
	"path/filepath"

	v1 "k8s.io/api/core/v1"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// startupLimit is a limit the start-up snapshot found, and the directory it
// was on.
//
// D1 (#318): the limit is dropped once the path stops being that volume's: a
// PV on it is deleted and no other is known to be on it (sharedPathLocked),
// orphan removal frees it, no PV names it, or another directory is there (os.SameFile, as usageMeasurement.sameSubject). A
// Released PV still names its path. The recorded usage
// (priorUsageFromDisk) stays except on orphan removal: it never decides, it
// only makes the guard read or measure what is there now, so data a deleted
// PV left behind is still guarded. Cost: data written after the start into a
// directory whose limit was dropped is not refused, only reported
// (UsageAboveLimit); a directory recreated behind the agent with the old inode
// number, its PV still there, keeps the old limit. Escape hatch: restart the
// agent.
type startupLimit struct {
	bytes uint64
	dir   os.FileInfo
}

// startupLimitLocked is the start-up limit of the directory now at path, 0 if
// there is none. Caller holds mu.
func (a *QuotaAgent) startupLimitLocked(path string) uint64 {
	limit, ok := a.priorEnforcedFromDisk[path]
	if !ok {
		return 0
	}
	if info, err := os.Lstat(path); err == nil && !os.SameFile(limit.dir, info) {
		delete(a.priorEnforcedFromDisk, path)
		slog.Debug("Dropped the start-up limit of a replaced directory", "path", path)
		return 0
	}
	return limit.bytes
}

// unlimitedSinceStartLocked reports whether the directory now at path was
// there when the agent started and has had no limit since.
//
// D53 (#90): only the data of such a directory is refused although a refusal
// leaves it without a limit (noLimitToKeep), so that a first installation puts
// no small limit under a running workload. The directory decides, not the path
// or the usage recorded for it: a limit seen at start-up or set since, another
// directory at the path, or none (seen at the deletion of its PV or at an
// attempt), ends it. A deleted PV does not: its directory may be retained.
// Which directories there were is noted once, before the first report read, so
// a report that fails for a while adds none made meanwhile.
// Cost: one FileInfo for each directory without a limit, until a restart. One
// more than two levels down that no mapping line names is not known, and judged
// as made later. One removed and made again unseen on the same inode number
// counts as the old one, as does one whose limit was lifted while the agent was
// down. Escape hatch: raise the capacity, or remove the data.
// Caller holds mu.
func (a *QuotaAgent) unlimitedSinceStartLocked(path string) bool {
	dir, ok := a.unlimitedAtStart[path]
	if !ok {
		return false
	}
	info, err := os.Lstat(path)
	if os.IsNotExist(err) || err == nil && !os.SameFile(dir, info) {
		delete(a.unlimitedAtStart, path)
		return false
	}
	return true
}

// pruneStartupLimits drops the limits of paths no listed PV names, in any
// phase: a deletion the watch missed, or orphan clean-up by an earlier run.
func (a *QuotaAgent) pruneStartupLimits(named map[string]struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for path := range a.priorEnforcedFromDisk {
		if _, ok := named[path]; !ok {
			delete(a.priorEnforcedFromDisk, path)
		}
	}
}

// noteBoundPaths records which path each Bound PV in a full list is on,
// whether or not this agent manages it.
func (a *QuotaAgent) noteBoundPaths(pvs []v1.PersistentVolume) {
	paths := make(map[string]string, len(pvs))
	for i := range pvs {
		if pvs[i].Status.Phase == v1.VolumeBound {
			paths[pvs[i].Name] = a.mapPV(&pvs[i]).Path
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.boundPaths = paths
}

// sharedPathLocked reports whether a PV other than name is known to be on
// path: listed as Bound, or applied by this process and not deleted. It asks
// the API nothing, so a PV bound since the last list and not yet applied is
// not seen. Caller holds mu.
func (a *QuotaAgent) sharedPathLocked(path, name string) bool {
	for other, p := range a.boundPaths {
		if other != name && p == path {
			return true
		}
	}
	for other, owner := range a.quotaOwners {
		if other != name && owner.path == path {
			return true
		}
	}
	return false
}

// dirIdentities is what is at each directory a quota report can name: the two
// levels it walks, and the mapped ones. Taken before the report is read, so
// that a directory replaced meanwhile is told apart. A path missing here (a
// btrfs subvolume deeper than the walk) is not checked.
func (a *QuotaAgent) dirIdentities() map[string]os.FileInfo {
	dirs := make(map[string]os.FileInfo)
	note := func(path string) {
		if info, err := os.Lstat(path); err == nil && info.IsDir() {
			dirs[path] = info
		}
	}
	// An unreadable directory or file fails the report read too, or leaves
	// its paths unchecked.
	top, _ := os.ReadDir(a.nfsBasePath)
	for _, entry := range top {
		path := filepath.Join(a.nfsBasePath, entry.Name())
		note(path)
		if !entry.IsDir() {
			continue
		}
		sub, _ := os.ReadDir(path)
		for _, child := range sub {
			note(filepath.Join(path, child.Name()))
		}
	}
	mapped, _ := quota.ReadProjectsFile(a.projectsFile)
	for _, path := range mapped {
		note(path)
	}
	return dirs
}
