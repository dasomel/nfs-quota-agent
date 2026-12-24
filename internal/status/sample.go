package status

import (
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// The percentages of a limit at which usage is reported. The events and the
// chart's NFSQuotaUsageHigh alert take above NearLimitPct as near the limit,
// the nfs_quota_warning_count metric takes NearLimitPct itself too; all take
// ExceededPct and above as at it.
const (
	NearLimitPct = 90
	ExceededPct  = 100
)

// UsageSample is one collection of the export's disk and directory usage,
// shared by the metrics exposition and the usage events. It is not written
// after it is published.
type UsageSample struct {
	At   time.Time  // when the collection started: the values are no newer
	Disk *DiskUsage // nil when it could not be read
	Dirs []DirUsage // empty when they could not be listed
	// ReportFailed says the quota report was not read, so that a zero Quota in
	// Dirs does not mean there is no limit.
	ReportFailed bool
}

// CollectUsage runs the filesystem detection, the quota report and the
// directory walks behind one sample. At is left to the caller.
func CollectUsage(basePath, projectsFile, projidFile string) *UsageSample {
	sample := &UsageSample{}
	if disk, err := GetDiskUsage(basePath); err == nil {
		sample.Disk = disk
	}
	fsType, _ := quota.DetectFSType(basePath)
	dirs, reportErr, err := dirUsages(basePath, fsType, projectsFile, projidFile)
	if err == nil {
		sample.Dirs = dirs
	}
	// An undetected or unsupported filesystem has no report to read.
	sample.ReportFailed = reportErr != nil || fsType != "xfs" && fsType != "ext4" && fsType != "btrfs"
	return sample
}
