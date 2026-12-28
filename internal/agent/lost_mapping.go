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
	"errors"
	"log/slog"
	"os"
	"slices"
	"strconv"

	v1 "k8s.io/api/core/v1"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// mappingCheck is one full sync's reading of the two mapping files.
type mappingCheck struct {
	ids   map[string][]string // path -> project IDs, from projects
	names map[string]string   // project ID -> name, from projid
	// missing is what this sync found without a line: path -> PV name.
	missing map[string]string
}

// beginMappingCheck reads the mapping files for one full sync, nil for no
// check.
//
// D1 (#320): a limit whose mapping line is gone (removed by hand, an older
// mapping file restored) is no longer reported, a smaller request is refused
// for want of its usage, and an unchanged one is a cache hit that never writes
// the line back. So the full sync applies again a limit this process applied
// for a PV once the line giving its path the ID it applied is gone, or that ID
// has no name in projid, in two full syncs in a row: another process
// rewriting a file in place shows it cut short for a moment. The limit applied
// is the one in force (D4), with the checks of every apply (HA, path, overlap,
// enforcement, conflicts) but without the shrink guard, which an unchanged
// limit does not need; a replaced directory gets the guard (D3). A file that
// cannot be read says nothing: it neither counts nor resets. Only on XFS and
// ext4, not on a standby, and detected only by the full sync. Cost: two reads
// per sync, and the line is back one sync interval late at best. What keeps
// reverting a file, or removes lines on purpose, causes an apply every other
// sync while the PV is bound. Escape hatch: stop the agent before editing the
// files, or delete the PV.
func (a *QuotaAgent) beginMappingCheck() *mappingCheck {
	if a.fsType != quota.FSTypeXFS && a.fsType != quota.FSTypeExt4 {
		return nil
	}
	if !a.HAActive() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.mappingMissing = nil
		return nil
	}
	projects, err := quota.ReadProjectsFile(a.projectsFile)
	if err != nil {
		slog.Warn("Failed to read projects file, not checking for lost project mappings", "error", err)
		return nil
	}
	names, err := quota.ReadProjidFile(a.projidFile)
	if err != nil {
		slog.Warn("Failed to read projid file, not checking for lost project mappings", "error", err)
		return nil
	}
	c := &mappingCheck{ids: make(map[string][]string, len(projects)), names: names, missing: make(map[string]string)}
	for id, path := range projects {
		c.ids[path] = append(c.ids[path], id)
	}
	return c
}

// lost says which line localPath lacks, "" if none. id is the ID this process
// applied to it: lines of other IDs neither replace that one nor, beside it,
// count against it. A path held only by others is for the apply's conflict
// handling, which overwrites nothing. With no id ("") any named line counts.
func (c *mappingCheck) lost(localPath, id string) string {
	ids := c.ids[localPath]
	if len(ids) == 0 {
		return "no line for the path in the projects file"
	}
	if id != "" {
		if !slices.Contains(ids, id) {
			return "the projects file gives the path only to other project IDs"
		}
		ids = []string{id}
	}
	for _, id := range ids {
		if _, named := c.names[id]; named {
			return ""
		}
	}
	return "no name line for its project ID in the projid file"
}

// checkMapping makes the coming attempt for pv restore its mapping if that was
// already missing in the previous full sync (D1). An entry that was to be
// applied again anyway counts too: its request may be one the shrink guard
// cannot judge without the line.
func (a *QuotaAgent) checkMapping(c *mappingCheck, pv *v1.PersistentVolume, localPath string) {
	if c == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	entry, ok := a.appliedQuotas[localPath]
	if !ok || entry.pvName != pv.Name || entry.enforcedBytes == 0 || entry.restore {
		return
	}
	var id string
	if owner, ok := a.quotaOwners[pv.Name]; ok && owner.uid == pv.UID && owner.path == localPath {
		id = strconv.FormatUint(uint64(owner.projectID), 10)
	}
	reason := c.lost(localPath, id)
	switch {
	case reason == "":
	case a.mappingMissing[localPath] != pv.Name:
		c.missing[localPath] = pv.Name
	default:
		entry.reapply, entry.restore = true, true
		a.appliedQuotas[localPath] = entry
		slog.Warn("Project mapping lost, applying the quota again", "pv", pv.Name, "path", localPath, "reason", reason)
	}
}

// finishMappingCheck keeps what this sync found missing for the next one.
func (a *QuotaAgent) finishMappingCheck(c *mappingCheck) {
	if c == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mappingMissing = c.missing
}

// errMappingRestored ends an attempt that wrote a lost mapping line back with
// the limit in force; the request is another attempt's (D4).
var errMappingRestored = errors.New("project mapping restored")

// ownerOf is the quotaOwner of a limit just applied to path.
func (a *QuotaAgent) ownerOf(path, projectName string, projectID uint32, enforcedBytes int64) quotaOwner {
	dir, _ := os.Lstat(path)
	return quotaOwner{path: path, project: projectName, projectID: projectID, enforcedBytes: enforcedBytes, dir: dir}
}

// replacedSinceApplyLocked says whether another directory is at path than the
// one this process applied pvName's limit to.
//
// D3 (#320): such a directory may hold more than the limit, so it is judged as
// after a restart, by measuring it, and is not given the limit blindly. Cost:
// one lstat per apply; a remount that renumbers the device costs one walk; a
// new directory with the old inode number is not told apart. Escape hatch:
// restart the agent, or restore the mapping line by hand. Caller holds mu.
func (a *QuotaAgent) replacedSinceApplyLocked(pvName, path string) bool {
	owner, ok := a.quotaOwners[pvName]
	if !ok || owner.path != path || owner.dir == nil {
		return false
	}
	info, err := os.Lstat(path)
	return err == nil && !os.SameFile(owner.dir, info)
}

// ownProjectIDLocked returns the ID this process applied to pv's directory when
// only its name line is gone: the ID then counts as orphaned, so
// generateProjectID would pick another one, which the projects line refuses.
//
// D2 (#320): the projects line must still give that ID to this path. Cost: none
// beyond a cached read in that state. Escape hatch: restart the agent, which
// forgets the ID, and repair the files by hand. Caller holds mu.
func (a *QuotaAgent) ownProjectIDLocked(pv *v1.PersistentVolume, localPath, projectName string) (uint32, bool) {
	owner, ok := a.quotaOwners[pv.Name]
	if !ok || owner.uid != pv.UID || owner.path != localPath || owner.project != projectName ||
		a.knownProjectIDs[owner.projectID] != orphanedProjectIDSentinel {
		return 0, false
	}
	projects, err := quota.ReadProjectsFile(a.projectsFile)
	if err != nil || projects[strconv.FormatUint(uint64(owner.projectID), 10)] != localPath {
		return 0, false
	}
	a.knownProjectIDs[owner.projectID] = projectName
	return owner.projectID, true
}
