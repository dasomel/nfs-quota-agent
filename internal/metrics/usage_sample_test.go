package metrics

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/status"
)

type countingRunner struct{ calls []string }

func (r *countingRunner) Run(name string, args ...string) ([]byte, error) {
	r.calls = append(r.calls, name+" "+strings.Join(args, " "))
	return []byte("Filesystem Type\n/dev/x xfs\n"), nil
}

func scrape(c *Collector) string {
	w := httptest.NewRecorder()
	c.handleMetrics(w, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	return w.Body.String()
}

// With no sample, a scrape neither runs a command nor finds the directories
// that are there.
func TestScrapePerformsNoCollection(t *testing.T) {
	runner := &countingRunner{}
	defer quota.SetCommandRunnerForTesting(runner)()
	base := t.TempDir()
	mkdirs(t, base, "pvc-1")
	c := &Collector{agent: &fakeAgent{basePath: base}}
	var body string
	for range 5 {
		body = scrape(c)
	}
	if len(runner.calls) != 0 {
		t.Errorf("scrapes ran %q", runner.calls)
	}
	for _, absent := range []string{"nfs_quota_used_bytes{", "nfs_disk_total_bytes{", "nfs_quota_directories_total "} {
		if strings.Contains(body, absent) {
			t.Errorf("%s present without a sample", absent)
		}
	}
	if !strings.Contains(body, "nfs_quota_agent_info{") {
		t.Error("agent series missing")
	}
}

// Usage is absent, not zero, until there is a sample, and a later sample shows
// at the next scrape although the agent series are still cached.
func TestScrapeFormatsTheLatestSample(t *testing.T) {
	agent := &fakeAgent{basePath: "/e"}
	c := &Collector{agent: agent}
	before := parseExposition(t, scrape(c))
	wantSeries(t, before, "nfs_quota_usage_sample_timestamp_seconds{}", "0")
	for key := range before {
		if strings.HasPrefix(key, "nfs_disk_") || strings.HasPrefix(key, "nfs_quota_used") ||
			strings.HasPrefix(key, "nfs_quota_limit") || strings.HasPrefix(key, "nfs_quota_directories") {
			t.Errorf("%s before the first sample", key)
		}
	}
	wantSeries(t, before, "nfs_quota_applied_total{}", "0")

	for _, used := range []uint64{1, 2} {
		agent.sample = &status.UsageSample{
			At:   time.Unix(int64(100*used), 0),
			Disk: &status.DiskUsage{Total: 10 * used},
			Dirs: []status.DirUsage{{Path: "/e/a", Used: used}},
		}
		got := parseExposition(t, scrape(c))
		wantSeries(t, got, "nfs_quota_usage_sample_timestamp_seconds{}", strconv.FormatUint(100*used, 10))
		wantSeries(t, got, "nfs_quota_used_bytes{directory=a,pv=,pvc=}", strconv.FormatUint(used, 10))
		wantSeries(t, got, "nfs_disk_total_bytes{path=/e}", strconv.FormatUint(10*used, 10))
	}
}
