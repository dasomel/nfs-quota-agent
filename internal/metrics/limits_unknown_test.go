package metrics

import (
	"strings"
	"testing"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// Unknown limits export no warning or exceeded count, and say so; both return
// with the report.
func TestUnreadReportExportsNoCounts(t *testing.T) {
	agent := &fakeAgent{basePath: "/e"}
	c := &Collector{agent: agent}
	for _, failed := range []bool{false, true, false} {
		agent.sample = &status.UsageSample{At: time.Unix(1, 0), ReportFailed: failed,
			Dirs: []status.DirUsage{{Path: "/e/a", Used: 1}}}
		body := scrape(c)
		available := "nfs_quota_report_available 1\n"
		if failed {
			available = "nfs_quota_report_available 0\n"
		}
		if !strings.Contains(body, available) {
			t.Errorf("failed=%v: no %q", failed, available)
		}
		for _, series := range []string{"\nnfs_quota_warning_count ", "\nnfs_quota_exceeded_count "} {
			if strings.Contains(body, series) == failed {
				t.Errorf("failed=%v: %q present = %v", failed, series, failed)
			}
		}
		// The count takes 90% itself, unlike the alert.
		for _, help := range []string{
			"# HELP nfs_quota_warning_count Number of directories with usage of 90% or more\n",
			"# HELP nfs_quota_exceeded_count Number of directories with usage of 100% or more\n",
		} {
			if strings.Contains(body, help) == failed {
				t.Errorf("failed = %v, help %q: present = %v", failed, help, failed)
			}
		}
		// It counts every directory, with a limit or without.
		if !strings.Contains(body, "# HELP nfs_quota_directories_total Total number of directories\n") {
			t.Errorf("failed=%v: the directory count's HELP", failed)
		}
		if !strings.Contains(body, "nfs_quota_directories_total 1") {
			t.Errorf("failed=%v: the directory count is known", failed)
		}
	}
}
