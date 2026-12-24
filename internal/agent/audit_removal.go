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
	"os"
	"strconv"

	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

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
}

// trackQuotaOwnerLocked notes an applied limit. Caller holds mu.
func (a *QuotaAgent) trackQuotaOwnerLocked(pv *v1.PersistentVolume, owner quotaOwner) {
	owner.uid = pv.UID
	// A PV recreated under the same name ends its predecessor.
	if previous, ok := a.quotaOwners[pv.Name]; ok && previous.uid != pv.UID {
		a.recordPVDeletedLocked(pv.Name)
	}
	a.quotaOwners[pv.Name] = owner
}

// recordPVDeletedLocked writes the DELETE entry for a deleted PV, once. The
// limit and mapping stay on disk until a takeover or orphan clean-up removes
// them, each with an entry of its own. Caller holds mu.
func (a *QuotaAgent) recordPVDeletedLocked(name string) {
	owner, ok := a.quotaOwners[name]
	if !ok {
		return
	}
	delete(a.quotaOwners, name)
	if a.auditLogger != nil {
		a.auditLogger.LogQuotaDelete(name, owner.path, owner.project, owner.projectID, nil,
			audit.Removal{Reason: audit.ReasonPVDeleted, OldQuota: owner.enforcedBytes, FSType: a.fsType})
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
	a.mu.Lock()
	defer a.mu.Unlock()
	for name, uid := range before {
		if now, ok := exists[name]; ok && now == uid {
			continue
		}
		if owner, ok := a.quotaOwners[name]; ok && owner.uid == uid {
			a.recordPVDeletedLocked(name)
		}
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

// recordRetired writes one DELETE entry per project removed for pvName.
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
