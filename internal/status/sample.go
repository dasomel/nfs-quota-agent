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
	ReportError  error // why, when ReportFailed
}

// CollectUsage runs the filesystem detection, the quota report and the
// directory walks behind one sample. At is left to the caller.
func CollectUsage(basePath, projectsFile, projidFile string) *UsageSample {
	sample := &UsageSample{}
	if disk, err := GetDiskUsage(basePath); err == nil {
		sample.Disk = disk
	}
	fsType, detectErr := quota.DetectFSType(basePath)
	dirs, unknown, err := ReadDirUsages(basePath, fsType, projectsFile, projidFile)
	if err == nil {
		sample.Dirs = dirs
	}
	if unknown != nil {
		unknown.SetDetectError(detectErr)
		sample.ReportFailed, sample.ReportError = true, unknown
	}
	return sample
}
