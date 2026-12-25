package metrics

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/status"
)

type deniedReport struct{}

func (deniedReport) Run(name string, _ ...string) ([]byte, error) {
	if name == "df" {
		return []byte("Filesystem Type\n/dev/x xfs\n"), nil
	}
	return []byte("XFS_GETQUOTA: Operation not permitted\n"), nil
}

func TestDeniedReportExportsUnavailable(t *testing.T) {
	defer quota.SetCommandRunnerForTesting(deniedReport{})()
	base := t.TempDir()
	if err := os.Mkdir(filepath.Join(base, "pvc-a"), 0o750); err != nil {
		t.Fatal(err)
	}
	agent := &fakeAgent{basePath: base, sample: status.CollectUsage(base, "/none", "/none")}
	body := scrape(&Collector{agent: agent})
	if !strings.Contains(body, "nfs_quota_report_available 0\n") {
		t.Errorf("no unavailable gauge:\n%s", body)
	}
	for _, series := range []string{"\nnfs_quota_limit_bytes{", "\nnfs_quota_warning_count ", "\nnfs_quota_exceeded_count "} {
		if strings.Contains(body, series) {
			t.Errorf("%q present", series)
		}
	}
}
