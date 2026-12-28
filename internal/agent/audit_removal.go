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
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// maxLeftoverFailures bounds the failures remembered to record each only once.
const maxLeftoverFailures = 1000

// quotaOwner is a PV this process applied a limit for and whose deletion it
// has not recorded yet.
//
// D4: taking the entry out of quotaOwners under mu is what makes the DELETE
// audit entry unique, whether the watch or the periodic sync sees the
// deletion first. appliedQuotas cannot serve: the sync also drops its entries
// for a Released PV, which still exists. Cost: a PV deleted while the agent
// was not running is not recorded.
type quotaOwner struct {
	uid           types.UID
	path, project string
	projectID     uint32
	enforcedBytes int64
	// refused: a smaller size was refused only over a sharer (D31), so this
	// PV no longer claims enforcedBytes. The next apply replaces the record.
	refused bool
}

// trackQuotaOwnerLocked notes an applied limit. Caller holds mu.
func (a *QuotaAgent) trackQuotaOwnerLocked(pv *v1.PersistentVolume, owner quotaOwner) {
	owner.uid = pv.UID
	// A PV recreated under the same name ends its predecessor.
	if previous, ok := a.quotaOwners[pv.Name]; ok && previous.uid != pv.UID {
		// Written under mu, like the CREATE and UPDATE entries of this same
		// apply, which already wait for the audit writer here.
		a.takeDeletedOwnerLocked(pv.Name, false)()
	}
	a.quotaOwners[pv.Name] = owner
}

// takeDeletedOwnerLocked returns what writes the DELETE entry for a deleted PV,
// once. The limit and mapping stay on disk until a takeover or orphan clean-up
// removes them, each with an entry of its own. Caller holds mu.
//
// keepPath leaves what is known about the path, which another PV is on
// (forgetAppliedQuotaForPV).
//
// D11: the caller writes after releasing mu, so that a slow audit disk does not
// stop other PVs from being applied. Cost: the entry can land in the log after
// one written for a later apply.
func (a *QuotaAgent) takeDeletedOwnerLocked(name string, keepPath bool) (write func()) {
	owner, ok := a.quotaOwners[name]
	if !ok {
		return func() {}
	}
	delete(a.quotaOwners, name)
	// D2 (#318): what is cached for the deleted PV goes with it, also when the
	// watch missed the deletion and another PV is on the path already: a PV
	// of the same name would be served by its cache entry and get no limit.
	// Cost: after a missed deletion, data written after the agent started is
	// not refused to a new PV on the path, of the same name (any filesystem)
	// or a new one (btrfs): it is applied and reported as UsageAboveLimit,
	// where the applied cache refused it. A delivered delete event has the
	// same outcome. A PV that shared the path all along loses that guard
	// too. Only PVs this process applied are known here. Escape hatch: the
	// sync drops the start-up limit of a path no PV names.
	if !keepPath {
		delete(a.priorEnforcedFromDisk, owner.path)
		if a.appliedQuotas[owner.path].pvName == name {
			delete(a.appliedQuotas, owner.path)
		}
	}
	return func() {
		if a.auditLogger != nil {
			a.auditLogger.LogQuotaDelete(name, owner.path, owner.project, owner.projectID, nil,
				audit.Removal{Reason: audit.ReasonPVDeleted, OldQuota: owner.enforcedBytes, FSType: a.fsType})
		}
	}
}

// quotaOwnerUIDs is taken before a PV list, so that a PV applied after the
// list was made is not taken for a deleted one.
func (a *QuotaAgent) quotaOwnerUIDs() map[string]types.UID {
	a.mu.Lock()
	defer a.mu.Unlock()
	uids := make(map[string]types.UID, len(a.quotaOwners))
	for name, owner := range a.quotaOwners {
		uids[name] = owner.uid
	}
	return uids
}

// recordMissedDeletions covers deletions the watch did not deliver.
func (a *QuotaAgent) recordMissedDeletions(before map[string]types.UID, listed []v1.PersistentVolume) {
	exists := make(map[string]types.UID, len(listed))
	for i := range listed {
		exists[listed[i].Name] = listed[i].UID
	}
	var writes []func()
	a.mu.Lock()
	for name, uid := range before {
		if now, ok := exists[name]; ok && now == uid {
			continue
		}
		if owner, ok := a.quotaOwners[name]; ok && owner.uid == uid {
			writes = append(writes, a.takeDeletedOwnerLocked(name, false))
		}
	}
	a.mu.Unlock()
	for _, write := range writes {
		write()
	}
}

// mappedPaths reads which directory each project ID has, for the audit entry
// of a mapping about to be removed.
func (a *QuotaAgent) mappedPaths() map[string]string {
	paths := map[string]string{}
	if data, err := os.ReadFile(a.projectsFile); err == nil {
		quota.ForEachMappingLine(data, func(id, path string) bool {
			paths[id] = path
			return true
		})
	}
	return paths
}

// recordSwept writes the CLEANUP entry of an attempt to delete a leftover.
//
// D12: every sweep retries, so the same failure of the same path is recorded
// once, until its error changes or it succeeds. Cost: the memory is lost on a
// restart, and past maxLeftoverFailures paths a failure is recorded each time.
func (a *QuotaAgent) recordSwept(path string, err error) {
	a.orphanMu.Lock()
	previous, known := a.leftoverFailures[path]
	repeated := err != nil && known && previous == err.Error()
	switch {
	case err == nil:
		delete(a.leftoverFailures, path)
	case known || len(a.leftoverFailures) < maxLeftoverFailures:
		a.leftoverFailures[path] = err.Error()
	}
	a.orphanMu.Unlock()
	if !repeated && a.auditLogger != nil {
		a.auditLogger.LogCleanup(path, filepath.Base(path), 0, err)
	}
}

// forgetGoneLeftovers drops the failures of leftovers that no longer exist.
func (a *QuotaAgent) forgetGoneLeftovers(found []string) {
	a.orphanMu.Lock()
	defer a.orphanMu.Unlock()
	maps.DeleteFunc(a.leftoverFailures, func(path, _ string) bool { return !slices.Contains(found, path) })
}

// recordRetired writes one DELETE entry per project removed for pvName. It is
// called under mu: it has to precede the CREATE of the same apply, which is
// written under mu too.
func (a *QuotaAgent) recordRetired(claim quota.ProjectClaim, paths map[string]string, localPath, pvName string, err error) {
	if a.auditLogger == nil {
		return
	}
	for _, id := range claim.IDs {
		n, _ := strconv.ParseUint(id, 10, 32) // ConflictingProjects validated it
		path := paths[id]
		if path == "" {
			path = localPath
		}
		a.auditLogger.LogQuotaDelete("", path, claim.NameOf[id], uint32(n), err,
			audit.Removal{Reason: audit.ReasonPathTakenOver, ReplacedByPV: pvName, FSType: a.fsType})
	}
}
