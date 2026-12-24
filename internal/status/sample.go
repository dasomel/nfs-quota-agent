package status

import (
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// Usage at or above these percentages of a limit is reported: above
// NearLimitPct as near the limit, from ExceededPct as at it. The chart's
// NFSQuotaUsageHigh and NFSQuotaUsageExceeded alerts use the same numbers.
const (
	NearLimitPct = 90
	ExceededPct  = 100
)

// UsageSample is one collection of the export's disk and directory usage,
// shared by the metrics exposition and the usage events. It is not written
// after it is published.
type UsageSample struct {
	At   time.Time  // when the collection ended
	Disk *DiskUsage // nil when it could not be read
	Dirs []DirUsage // empty when they could not be listed
}

// CollectUsage runs the filesystem detection, the quota report and the
// directory walks behind one sample. At is left to the caller.
func CollectUsage(basePath, projectsFile, projidFile string) *UsageSample {
	sample := &UsageSample{}
	if disk, err := GetDiskUsage(basePath); err == nil {
		sample.Disk = disk
	}
	fsType, _ := quota.DetectFSType(basePath)
	if dirs, err := GetDirUsages(basePath, fsType, projectsFile, projidFile); err == nil {
		sample.Dirs = dirs
	}
	return sample
}
