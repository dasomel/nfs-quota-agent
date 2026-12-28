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
	"fmt"
	"log/slog"
	"slices"
	"strconv"

	v1 "k8s.io/api/core/v1"

	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// mappingCheck is one full sync's reading of the two mapping files.
type mappingCheck struct {
	ids   map[string][]string // path -> project IDs, from projects
	names map[string]string   // project ID -> name, from projid
	// missing is what this sync leaves without a line, by path.
	missing map[string]missingLine
	// locked is set once another process held the lock past the wait: the other
	// volumes are left for the next sync instead of each waiting as long.
	locked bool
}

// missingLine is a line a full sync found missing and did not write.
type missingLine struct {
	pv       string
	reported string // the kind of trouble warned about, "" for none
}

// beginMappingCheck reads the mapping files for one full sync, nil for no
// check.
//
// D1 (#320): a lost mapping line (removed by hand, an older file restored)
// leaves the kernel's limit and the directory's project tag as they were, but
// the report no longer shows the volume: a smaller request is refused and an
// unchanged one never writes the line back. So once a line of a volume this
// process limited is missing in two full syncs in a row (a file rewritten in
// place shows as cut short for a moment), only the lines are written back. No
// quota command runs, so no limit changes. A file that cannot be read neither
// counts nor resets. XFS and ext4 only, not on a standby, found only by the
// full sync.
// Cost: two cached reads per sync; the line is back an interval late at best,
// and lines removed on purpose come back while the PV is bound. After a restart
// nothing is known, and nothing is written. Escape hatch: stop the agent before
// editing the files, or delete the PV.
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
	c := &mappingCheck{ids: make(map[string][]string, len(projects)), names: names, missing: make(map[string]missingLine)}
	for id, path := range projects {
		c.ids[path] = append(c.ids[path], id)
	}
	return c
}

// lost says which line of project id at localPath is missing, "" if none.
// Lines of other IDs beside its own take nothing from the volume.
func (c *mappingCheck) lost(localPath, id string) string {
	if !slices.Contains(c.ids[localPath], id) {
		return "no line for the path under its project ID in the projects file"
	}
	if _, named := c.names[id]; !named {
		return "no name line for its project ID in the projid file"
	}
	return ""
}

// checkMapping writes pv's mapping lines back if they were already missing in
// the previous full sync (D1). It changes nothing else: what the PV says and
// what this pass then applies to it are as without the check.
//
// D2 (#320): the lines are written only for a directory that carries the
// project, asked of the kernel. A recreated or re-tagged one does not, whatever
// inode it got, and the old project's usage would approve limits for it. So
// nothing is written, also when the ID cannot be read. Cost: an ioctl per lost
// volume and sync. Escape hatch: apply the limit again (restart the agent).
//
// D4 (#320): lines that give the path or the ID to something else are not
// overwritten. The limit is still in the kernel, so the PV stays as it is; an
// apply, when one is due, resolves stale mappings as usual. Cost: until then
// only the log and an Event tell. Escape hatch: repair the files.
func (a *QuotaAgent) checkMapping(c *mappingCheck, pv *v1.PersistentVolume, localPath string, snap *passUsageSnapshot, unknown bool) {
	if c == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	// Under an unknown policy nothing is checked or written, and what the
	// last sync found is kept.
	if unknown {
		if previous := a.mappingMissing[localPath]; previous.pv == pv.Name {
			c.missing[localPath] = previous
		}
		return
	}
	// A missing entry or owner is zero and matches nothing. A PV that asks for
	// another project name is not given the old one.
	entry, owner := a.appliedQuotas[localPath], a.quotaOwners[pv.Name]
	if entry.pvName != pv.Name || owner.uid != pv.UID || owner.path != localPath ||
		owner.project != a.getProjectName(pv) {
		return
	}
	id := strconv.FormatUint(uint64(owner.projectID), 10)
	reason := c.lost(localPath, id)
	if reason == "" {
		return
	}
	previous := a.mappingMissing[localPath]
	second := previous.pv == pv.Name // the second sync in a row, or later
	state := missingLine{pv: pv.Name}
	if second {
		state.reported = previous.reported
	}
	c.missing[localPath] = state
	// report says whether kind is news, so that one episode warns once. Not
	// the error text: which of several conflicting lines it names follows map
	// order.
	report := func(kind string) bool {
		news := second && state.reported != kind
		if news {
			state.reported = kind
			c.missing[localPath] = state
		}
		return news
	}
	tag, err := quota.DirectoryProjectID(localPath)
	if err != nil || tag != owner.projectID {
		found := fmt.Sprintf("the directory carries project ID %d", tag)
		if err != nil {
			found = err.Error()
		}
		if report("tag") {
			slog.Warn("Project mapping lost, not writing it back: the directory is not known to carry the project",
				"pv", pv.Name, "path", localPath, "projectID", id, "reason", reason, "found", found)
		}
		return
	}
	// D3 (#320): with only the name line gone the ID counts as orphaned, and an
	// apply before the line is back would pick another one, which the projects
	// line refuses. It stays this project's. Cost: none. Escape hatch: restart
	// the agent.
	if name, taken := a.knownProjectIDs[owner.projectID]; !taken ||
		name == orphanedProjectIDSentinel && slices.Contains(c.ids[localPath], id) {
		a.knownProjectIDs[owner.projectID] = owner.project
	}
	if !second || !a.HAActive() || c.locked {
		return
	}
	err = quota.AddProject(localPath, owner.project, owner.projectID, a.projectsFile, a.projidFile, a.stateDir)
	switch {
	case errors.Is(err, quota.ErrProjectConflict):
		if report("conflict") {
			slog.Warn("Project mapping lost, not writing it back over other lines",
				"pv", pv.Name, "path", localPath, "projectID", id, "reason", reason, "error", err)
			a.eventRecorder.Event(pv, events.TypeWarning, events.QuotaDrifted,
				"Quota mapping for PV %s is not restored: %v", pv.Name, err)
		}
	case err != nil:
		c.locked = errors.Is(err, quota.ErrMappingFilesLocked)
		slog.Warn("Failed to write back a lost project mapping, trying again at the next sync",
			"pv", pv.Name, "path", localPath, "projectID", id, "reason", reason, "error", err)
	default:
		delete(c.missing, localPath)
		snap.restored = localPath
		slog.Warn("Project mapping lost, wrote its lines back",
			"pv", pv.Name, "path", localPath, "projectID", id, "reason", reason)
	}
}

// finishMappingCheck keeps what this sync left missing for the next one.
func (a *QuotaAgent) finishMappingCheck(c *mappingCheck) {
	if c == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mappingMissing = c.missing
}
