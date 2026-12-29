package agent

import (
	"fmt"
	"strconv"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// noLimitToKeep says that setting enforced bytes on path, under project id,
// takes no limit from anyone: the kernel holds no hard limit on the directory,
// and none under id that covers more data than the new one would. Anything
// that cannot be determined is false.
//
// D52: a size is refused over the data, a failed walk or one still to be made
// only while the directory is under a limit: it carries a project ID (btrfs: is
// a subvolume) with a hard limit. Otherwise the requested limit is set, without
// a walk. Reason: a refusal there leaves the volume to grow without bound,
// while a limit below the data loses nothing: writes stop and UsageAboveLimit
// reports it. The shrink guard and the check of a foreign ID except a directory
// under none since the agent started (#90, D53) and one another Bound PV is on.
// Not where id is limited above the new size and holds more than it: an ID
// follows the PV name, so that data is elsewhere. An unreadable tag, limit or
// usage refuses as before; a missing XFS or ext4 report row is no limit only
// while enforcement reads as on, since both tools can exit 0 on errors.
// Cost: a volume given a directory with more data than it asks for starts full;
// up to two report reads for each attempt that would refuse. Escape hatch:
// raise the capacity.
func (a *QuotaAgent) noLimitToKeep(path string, id uint32, enforced uint64) bool {
	if a.fsType == quota.FSTypeBtrfs {
		limit, listed, err := quota.GetBtrfsSubvolumeLimit(a.quotaPath, path)
		return err == nil && listed && limit == 0
	}
	tag, err := quota.DirectoryProjectID(path)
	if err != nil {
		return false
	}
	if tag != 0 {
		if limit, _, err := a.projectQuota(tag); err != nil || limit != 0 {
			return false
		}
	}
	limit, used, err := a.projectQuota(id)
	return err == nil && (limit <= enforced || used <= enforced)
}

// projectQuota is the hard limit and usage the kernel holds for id, both 0 for
// a project it has no record of.
func (a *QuotaAgent) projectQuota(id uint32) (limit, used uint64, err error) {
	var listed bool
	switch a.fsType {
	case quota.FSTypeXFS:
		limit, used, listed, err = quota.GetXFSProjectReportChecked(a.quotaPath, id)
	case quota.FSTypeExt4:
		limit, used, listed, err = quota.GetExt4ProjectReport(a.quotaPath, strconv.FormatUint(uint64(id), 10))
	default:
		return 0, 0, fmt.Errorf("no project quotas on %q", a.fsType)
	}
	if err == nil && !listed {
		err = quota.CheckEnforcement(a.fsType, a.quotaPath)
	}
	return limit, used, err
}
