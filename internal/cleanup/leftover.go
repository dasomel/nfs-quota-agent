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

package cleanup

import (
	"fmt"
	"strconv"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// halfRemoved lists the agent's name lines whose ID has no projects line: what
// is left when removing the projid line failed. A name a PV derives is one the
// agent may be adding right now (projid is written first), and an ID with a
// second name is not provably the agent's.
func halfRemoved(sets *activeSets, opts Options) ([]OrphanedQuota, error) {
	projects, projid, err := readBothLines(opts)
	if err != nil {
		return nil, err
	}
	mapped, ids, names := map[uint64]bool{}, map[uint64]int{}, map[string]int{}
	for _, l := range projects {
		if l.numbered {
			mapped[l.id] = true
		}
	}
	for _, l := range projid {
		names[l.key]++
		if l.numbered {
			ids[l.id]++
		}
	}
	var found []OrphanedQuota
	for _, l := range projid {
		if l.exact && !mapped[l.id] && ids[l.id] == 1 && names[l.key] == 1 && agentDerived(l.key, l.value) && !sets.names[l.key] {
			found = append(found, OrphanedQuota{ProjectID: l.value, ProjectName: l.key})
		}
	}
	return found, nil
}

// unlocatable is why no leftover may be removed, "" if it may.
func unlocatable(sets *activeSets) string {
	if sets.live.unknown == nil {
		return ""
	}
	return fmt.Sprintf("cannot locate every PV's data: %v", sets.live.unknown)
}

// D9: a leftover is never lifted, and obeys the same blocks as other orphans
// (refusal, a PV whose data cannot be located, the recheck). Its name line goes
// only once no limit is positively read back for its ID. Reason: this command
// removes lines only after the limit reads as lifted, so a genuine leftover has
// none; a limit in force means the files do not tell the whole story. Cost: a
// leftover whose limit was set again, or on a filesystem that cannot be read
// back, stays. Escape hatch: the manual procedure in the README.
func confirmNoLimit(basePath, fsType string, o OrphanedQuota) error {
	if fsType != quota.FSTypeExt4 {
		return confirmLifted(basePath, fsType, o)
	}
	limit, listed, err := quota.GetExt4ProjectHardLimit(basePath, o.ProjectID)
	switch {
	case err != nil:
		return fmt.Errorf("read back: %w", err)
	case limit != 0:
		return fmt.Errorf("a limit of %s is still reported", util.FormatBytes(int64(limit))) //nolint:gosec // G115: a parsed KB limit times 1024, only printed
	case !listed:
		return quota.CheckEnforcement(fsType, basePath)
	}
	return nil
}

// confirmLifted reads the hard limit back and fails unless there is none.
//
// D7: xfs_quota exits 0 on errors too, so on XFS a missing row counts only
// while the project quota state is also readable and enforced; repquota and
// setquota report failure by exit status. A failure either tool states in the
// output of a read that exited 0 is no read-back. Reason: a tool exiting 0 is
// not the limit being gone. Cost: with enforcement off, XFS lines and leftovers without
// an ext4 row are kept; an ext4 report without its closing blank lines is not a
// read-back either. Escape hatch: the manual procedure in the README.
//
// D14: both ext4 read-backs (here and confirmNoLimit) take the "#<id>" row of
// repquota -P -n -v, never a row by name. Reason: without -v a project using
// nothing is omitted although its limit is set, and a name column comes from
// the host's /etc/projid, which need not agree with --projid-file. Cost: this
// removes where the name-keyed read kept, when the host maps this name to a
// different ID; that is right, as the limit belongs to the other ID, which is
// neither lifted nor has a line removed. Escape hatch: check that ID with
// repquota -P -n -v and handle it by the manual procedure in the README.
func confirmLifted(basePath, fsType string, o OrphanedQuota) error {
	var limit uint64
	switch fsType {
	case quota.FSTypeXFS:
		n, err := strconv.ParseUint(o.ProjectID, 10, 32)
		if err != nil {
			return err
		}
		got, found, err := quota.GetXFSProjectHardLimitChecked(basePath, uint32(n))
		if err != nil {
			return fmt.Errorf("read back: %w", err)
		}
		if !found {
			return quota.CheckEnforcement(fsType, basePath)
		}
		limit = got
	case quota.FSTypeExt4:
		got, _, err := quota.GetExt4ProjectHardLimit(basePath, o.ProjectID)
		if err != nil {
			return fmt.Errorf("read back: %w", err)
		}
		limit = got
	default:
		return fmt.Errorf("cannot read back limits on %s", fsType)
	}
	if limit != 0 {
		return fmt.Errorf("a limit of %s is still reported", util.FormatBytes(int64(limit))) //nolint:gosec // G115: a parsed KB limit times 1024, only printed
	}
	return nil
}
