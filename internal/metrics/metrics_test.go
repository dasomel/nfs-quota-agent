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

package metrics

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// fakeAgent implements AgentInfo for tests.
type fakeAgent struct {
	basePath     string
	appliedCount int

	liveOK      bool
	liveReason  string
	readyOK     bool
	readyReason string

	queueDepth             int
	reconcileTotal         int64
	reconcileErrors        int64
	reconcileDurationSecs  float64
	verificationFailures   int64
	usageAboveLimit        int64
	lastSuccessfulFullSync time.Time

	// haActive is a *bool (not bool) so its zero value ("unset") can mean
	// "default to active" -- matching agent.QuotaAgent.HAActive's own
	// default of true when HA gating isn't configured, rather than every
	// existing test literal that doesn't set this field silently reading
	// as standby.
	haActive *bool

	pvStatus                     status.PVStatusCounts
	volumeLabels                 map[string]status.VolumeLabels
	enforced, enforcementChecked bool
	sample                       *status.UsageSample

	shrinkGuardPrimed             bool
	shrinkGuardPrimeFailures      int64
	storageClassBindingRejections map[string]int64

	reconcileRetryStats     map[string]int64
	reconcileBackoffBuckets []float64
	reconcileBackoffCounts  []int64
	reconcileBackoffSum     float64
	reconcileBackoffCount   int64
}

func (f *fakeAgent) BasePath() string       { return f.basePath }
func (f *fakeAgent) AppliedQuotaCount() int { return f.appliedCount }

func (f *fakeAgent) LivenessOK() (bool, string) {
	if f.liveReason == "" && f.liveOK {
		return true, "ok"
	}
	return f.liveOK, f.liveReason
}

func (f *fakeAgent) ReadinessOK() (bool, string) {
	if f.readyReason == "" && f.readyOK {
		return true, "ok"
	}
	return f.readyOK, f.readyReason
}

func (f *fakeAgent) ReconcileQueueDepth() int { return f.queueDepth }

func (f *fakeAgent) ReconcileStats() (total, errors int64, durationSeconds float64) {
	return f.reconcileTotal, f.reconcileErrors, f.reconcileDurationSecs
}

func (f *fakeAgent) VerificationFailures() int64 { return f.verificationFailures }
func (f *fakeAgent) UsageAboveLimit() int64      { return f.usageAboveLimit }

func (f *fakeAgent) LastSuccessfulFullSync() time.Time { return f.lastSuccessfulFullSync }

func (f *fakeAgent) PVStatusCounts() status.PVStatusCounts        { return f.pvStatus }
func (f *fakeAgent) LimitsEnforcement() (bool, bool)              { return f.enforced, f.enforcementChecked }
func (f *fakeAgent) VolumeLabels() map[string]status.VolumeLabels { return f.volumeLabels }

func (f *fakeAgent) UsageSample() *status.UsageSample { return f.sample }

func (f *fakeAgent) ShrinkGuardPrimed() bool         { return f.shrinkGuardPrimed }
func (f *fakeAgent) ShrinkGuardPrimeFailures() int64 { return f.shrinkGuardPrimeFailures }

func (f *fakeAgent) StorageClassBindingRejections() map[string]int64 {
	return f.storageClassBindingRejections
}

func (f *fakeAgent) HAActive() bool {
	if f.haActive == nil {
		return true
	}
	return *f.haActive
}

func (f *fakeAgent) ReconcileRetryStats() map[string]int64 { return f.reconcileRetryStats }

func (f *fakeAgent) ReconcileBackoffHistogram() (buckets []float64, counts []int64, sum float64, count int64) {
	return f.reconcileBackoffBuckets, f.reconcileBackoffCounts, f.reconcileBackoffSum, f.reconcileBackoffCount
}

func (f *fakeAgent) ReconcilePhaseHistogram() ([]float64, map[string][]int64, map[string]float64, map[string]int64) {
	return []float64{.001, 5}, map[string][]int64{"apply": {1, 1}}, map[string]float64{"apply": .011}, map[string]int64{"apply": 2}
}

// collected is a sample of dir as the agent's sampler takes it.
func collected(dir string) *status.UsageSample {
	sample := status.CollectUsage(dir, "/etc/projects", "/etc/projid")
	sample.At = time.Unix(1700000000, 0)
	return sample
}

func TestHandleMetrics_Basic(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "pvc-1"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	c := &Collector{agent: &fakeAgent{basePath: dir, appliedCount: 5, sample: collected(dir)}, version: "v1.2.3"}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	c.handleMetrics(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("content-type = %q, want text/plain prefix", ct)
	}

	body := w.Body.String()
	for _, want := range []string{
		`nfs_quota_agent_info{version="v1.2.3"} 1`,
		"nfs_disk_total_bytes",
		"nfs_disk_used_bytes",
		"nfs_disk_available_bytes",
		"nfs_disk_used_percent",
		`nfs_quota_used_bytes{directory="pvc-1",pv="",pvc=""}`,
		"nfs_quota_directories_total 1",
		"nfs_quota_usage_sample_timestamp_seconds 1700000000",
		"nfs_quota_applied_total 5",
		"nfs_quota_agent_reconcile_queue_depth",
		"nfs_quota_agent_reconcile_total",
		"# TYPE nfs_quota_agent_reconcile_phase_duration_seconds histogram",
		`nfs_quota_agent_reconcile_phase_duration_seconds_bucket{phase="apply",le="0.001"} 1`,
		`nfs_quota_agent_reconcile_phase_duration_seconds_bucket{phase="apply",le="5"} 2`,
		`nfs_quota_agent_reconcile_phase_duration_seconds_bucket{phase="apply",le="+Inf"} 2`,
		`nfs_quota_agent_reconcile_phase_duration_seconds_sum{phase="apply"} 0.011000000`,
		`nfs_quota_agent_reconcile_phase_duration_seconds_count{phase="apply"} 2`,
		"nfs_quota_agent_reconcile_errors_total",
		"nfs_quota_agent_reconcile_duration_seconds_sum",
		"nfs_quota_agent_verification_failures_total",
		"nfs_quota_agent_last_full_sync_timestamp_seconds",
		"nfs_quota_agent_ha_active 1", // fakeAgent's haActive is unset -> defaults to active, same as HA gating disabled
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\nfull body:\n%s", want, body)
		}
	}
}

func TestHandleMetrics_HAActiveReflectsStandby(t *testing.T) {
	dir := t.TempDir()
	standby := false
	c := &Collector{agent: &fakeAgent{basePath: dir, haActive: &standby}}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	c.handleMetrics(w, req)

	body := w.Body.String()
	if !strings.Contains(body, "nfs_quota_agent_ha_active 0") {
		t.Errorf("expected nfs_quota_agent_ha_active 0 for a standby instance\nfull body:\n%s", body)
	}
}

// TestHandleMetrics_ShrinkGuardPrimeState guards #93's observability half:
// both the gauge (primed or not) and the counter (cumulative failed prime
// attempts) must appear in /metrics, and the gauge must reflect a false
// ShrinkGuardPrimed as 0, not defaulting to "healthy."
func TestHandleMetrics_ShrinkGuardPrimeState(t *testing.T) {
	dir := t.TempDir()
	c := &Collector{agent: &fakeAgent{basePath: dir, shrinkGuardPrimed: false, shrinkGuardPrimeFailures: 3}}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	c.handleMetrics(w, req)

	body := w.Body.String()
	for _, want := range []string{
		"nfs_quota_agent_shrink_guard_primed 0",
		"nfs_quota_agent_shrink_guard_prime_failures_total 3",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\nfull body:\n%s", want, body)
		}
	}
}

func TestHandleMetrics_ReconcileQueueStats(t *testing.T) {
	dir := t.TempDir()
	lastSync := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	c := &Collector{agent: &fakeAgent{
		basePath:               dir,
		queueDepth:             7,
		reconcileTotal:         42,
		reconcileErrors:        3,
		reconcileDurationSecs:  12.5,
		verificationFailures:   2,
		usageAboveLimit:        3,
		lastSuccessfulFullSync: lastSync,
	}}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	c.handleMetrics(w, req)

	body := w.Body.String()
	for _, want := range []string{
		"nfs_quota_agent_reconcile_queue_depth 7",
		"nfs_quota_agent_reconcile_total 42",
		"nfs_quota_agent_reconcile_errors_total 3",
		"nfs_quota_agent_reconcile_duration_seconds_sum 12.5",
		"nfs_quota_agent_verification_failures_total 2",
		"nfs_quota_agent_usage_above_limit_total 3",
		fmt.Sprintf("nfs_quota_agent_last_full_sync_timestamp_seconds %d", lastSync.Unix()),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\nfull body:\n%s", want, body)
		}
	}
}

// TestHandleMetrics_ReconcileRetriesAndBackoffHistogram covers
// docs/adr/0002-kubernetes-events-and-retry-metrics.md's two new metrics:
// nfs_quota_agent_reconcile_retries_total{reason} and the
// nfs_quota_agent_reconcile_backoff_seconds histogram, including that the
// histogram's per-bucket counts are rendered CUMULATIVE (standard
// Prometheus histogram convention: bucket{le=X} counts every observation
// <= X, not just the ones landing in that exact bucket).
func TestHandleMetrics_ReconcileRetriesAndBackoffHistogram(t *testing.T) {
	dir := t.TempDir()
	c := &Collector{agent: &fakeAgent{
		basePath: dir,
		reconcileRetryStats: map[string]int64{
			"apply_error":             5,
			"verify_failed":           2,
			"policy_snapshot_pending": 1,
		},
		reconcileBackoffBuckets: []float64{0.005, 0.01, 0.5, 30},
		reconcileBackoffCounts:  []int64{1, 0, 2, 0}, // 1 obs at <=0.005s, 2 at <=0.5s, none above
		reconcileBackoffSum:     1.015,
		reconcileBackoffCount:   3,
	}}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	c.handleMetrics(w, req)

	body := w.Body.String()
	for _, want := range []string{
		`nfs_quota_agent_reconcile_retries_total{reason="apply_error"} 5`,
		`nfs_quota_agent_reconcile_retries_total{reason="verify_failed"} 2`,
		`nfs_quota_agent_reconcile_retries_total{reason="policy_snapshot_pending"} 1`,
		// Cumulative: bucket 0.01's count (1) must include bucket 0.005's
		// own observation, and bucket 0.5's count (3) must include both
		// earlier buckets.
		`nfs_quota_agent_reconcile_backoff_seconds_bucket{le="0.005"} 1`,
		`nfs_quota_agent_reconcile_backoff_seconds_bucket{le="0.01"} 1`,
		`nfs_quota_agent_reconcile_backoff_seconds_bucket{le="0.5"} 3`,
		`nfs_quota_agent_reconcile_backoff_seconds_bucket{le="30"} 3`,
		`nfs_quota_agent_reconcile_backoff_seconds_bucket{le="+Inf"} 3`,
		"nfs_quota_agent_reconcile_backoff_seconds_sum 1.015000",
		"nfs_quota_agent_reconcile_backoff_seconds_count 3",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q\nfull body:\n%s", want, body)
		}
	}
}

func TestHandleMetrics_LastFullSyncZeroWhenNeverSucceeded(t *testing.T) {
	dir := t.TempDir()
	c := &Collector{agent: &fakeAgent{basePath: dir}}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	c.handleMetrics(w, req)

	body := w.Body.String()
	if !strings.Contains(body, "nfs_quota_agent_last_full_sync_timestamp_seconds 0") {
		t.Errorf("expected last-full-sync metric to be 0 when no sync has ever succeeded\nfull body:\n%s", body)
	}
}

func TestHandleMetrics_NoDirectories(t *testing.T) {
	dir := t.TempDir()
	c := &Collector{agent: &fakeAgent{basePath: dir, sample: collected(dir), appliedCount: 0}}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	c.handleMetrics(w, req)

	body := w.Body.String()
	if strings.Contains(body, "nfs_quota_used_bytes") {
		t.Errorf("expected no per-directory metrics for an empty base path, got:\n%s", body)
	}
	if !strings.Contains(body, "nfs_quota_applied_total 0") {
		t.Errorf("expected applied total 0, got:\n%s", body)
	}
}

func TestHandleMetrics_DiskUsageError(t *testing.T) {
	c := &Collector{agent: &fakeAgent{basePath: "/nonexistent/path/for/nfs-quota-agent-test", sample: collected("/nonexistent/path/for/nfs-quota-agent-test"), appliedCount: 2}}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	c.handleMetrics(w, req)

	body := w.Body.String()
	if strings.Contains(body, "nfs_disk_total_bytes") {
		t.Errorf("expected no disk metrics for an invalid path, got:\n%s", body)
	}
	if !strings.Contains(body, "nfs_quota_applied_total 2") {
		t.Errorf("expected applied total metric to still be present, got:\n%s", body)
	}
}

func TestHandleMetrics_CachesWithinInterval(t *testing.T) {
	dir := t.TempDir()
	c := &Collector{agent: &fakeAgent{basePath: dir, appliedCount: 1}}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w1 := httptest.NewRecorder()
	c.handleMetrics(w1, req)

	// Stamp a sentinel body with a recent lastUpdate: a call within the
	// 30s freshness window preserves it and only appends the usage sample and live phase metrics.
	c.mu.Lock()
	c.metrics = "sentinel-content"
	c.lastUpdate = time.Now()
	c.mu.Unlock()

	w2 := httptest.NewRecorder()
	c.handleMetrics(w2, req)
	if w2.Body.String() != "sentinel-content"+c.usageMetrics()+c.phaseMetrics() {
		t.Fatalf("expected cached sentinel content, got %q", w2.Body.String())
	}
}

func TestHandleMetrics_RecomputesWhenStale(t *testing.T) {
	dir := t.TempDir()
	c := &Collector{agent: &fakeAgent{basePath: dir, appliedCount: 9}}

	c.mu.Lock()
	c.metrics = "stale-content"
	c.lastUpdate = time.Now().Add(-time.Minute)
	c.mu.Unlock()

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	w := httptest.NewRecorder()
	c.handleMetrics(w, req)

	if w.Body.String() == "stale-content" {
		t.Fatal("expected stale metrics to be recomputed")
	}
	if !strings.Contains(w.Body.String(), "nfs_quota_applied_total 9") {
		t.Fatalf("recomputed metrics missing applied total: %s", w.Body.String())
	}
}

func TestHandleHealth_Live(t *testing.T) {
	c := &Collector{agent: &fakeAgent{liveOK: true}}
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()
	c.handleHealth(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if got := strings.TrimSpace(w.Body.String()); got != "ok" {
		t.Fatalf("body = %q, want ok", got)
	}
}

func TestHandleHealth_Stalled(t *testing.T) {
	c := &Collector{agent: &fakeAgent{liveOK: false, liveReason: "sync loop stalled: last heartbeat 5m0s ago (threshold 2m0s)"}}
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	w := httptest.NewRecorder()
	c.handleHealth(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	if !strings.Contains(w.Body.String(), "stalled") {
		t.Fatalf("body = %q, want it to name the stall reason", w.Body.String())
	}
}

func TestHandleReady_Ready(t *testing.T) {
	c := &Collector{agent: &fakeAgent{readyOK: true}}
	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	w := httptest.NewRecorder()
	c.handleReady(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if got := strings.TrimSpace(w.Body.String()); got != "ok" {
		t.Fatalf("body = %q, want ok", got)
	}
}

func TestHandleReady_NotReady(t *testing.T) {
	c := &Collector{agent: &fakeAgent{readyOK: false, readyReason: "initial quota sync not yet completed"}}
	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	w := httptest.NewRecorder()
	c.handleReady(w, req)

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	if !strings.Contains(w.Body.String(), "initial quota sync") {
		t.Fatalf("body = %q, want it to name the failing check", w.Body.String())
	}
}

func TestUpdateMetrics_PVStatusAlwaysHasEveryStatus(t *testing.T) {
	c := &Collector{agent: &fakeAgent{basePath: t.TempDir()}}
	c.updateMetrics()
	for _, want := range []string{
		"# TYPE nfs_quota_agent_pv_status gauge\n",
		`nfs_quota_agent_pv_status{status="pending",reason=""} 0` + "\n",
		`nfs_quota_agent_pv_status{status="applied",reason=""} 0` + "\n",
		`nfs_quota_agent_pv_status{status="failed",reason=""} 0` + "\n",
	} {
		if !strings.Contains(c.metrics, want) {
			t.Errorf("missing %q in:\n%s", want, c.metrics)
		}
	}
	if n := strings.Count(c.metrics, "nfs_quota_agent_pv_status{"); n != 3 {
		t.Errorf("series = %d, want 3", n)
	}
}

func TestUpdateMetrics_PVStatusCounts(t *testing.T) {
	c := &Collector{agent: &fakeAgent{basePath: t.TempDir(), pvStatus: status.PVStatusCounts{
		Pending: 1, Applied: 4,
		Failed: map[string]int{"UnsafePath": 2, "EnforcementFailed": 3, "PathOverlap": 0},
	}}}
	c.updateMetrics()
	want := `nfs_quota_agent_pv_status{status="pending",reason=""} 1
nfs_quota_agent_pv_status{status="applied",reason=""} 4
nfs_quota_agent_pv_status{status="failed",reason=""} 0
nfs_quota_agent_pv_status{status="failed",reason="EnforcementFailed"} 3
nfs_quota_agent_pv_status{status="failed",reason="UnsafePath"} 2

`
	if !strings.Contains(c.metrics, want) {
		t.Errorf("missing %q in:\n%s", want, c.metrics)
	}
}

func TestUpdateMetrics_LimitsEnforced(t *testing.T) {
	for _, tc := range []struct {
		name              string
		enforced, checked bool
		wantChecked       string
		wantSample        string // "" means no sample
	}{
		{"not checked yet", false, false, "0", ""},
		{"enforced", true, true, "1", "nfs_quota_agent_limits_enforced 1"},
		{"not enforced", false, true, "1", "nfs_quota_agent_limits_enforced 0"},
	} {
		c := &Collector{agent: &fakeAgent{basePath: t.TempDir(), enforced: tc.enforced, enforcementChecked: tc.checked}}
		c.updateMetrics()
		if want := "\nnfs_quota_agent_limits_enforcement_checked " + tc.wantChecked + "\n"; !strings.Contains(c.metrics, want) {
			t.Errorf("%s: missing %q", tc.name, want)
		}
		var sample string
		for _, line := range strings.Split(c.metrics, "\n") {
			if strings.HasPrefix(line, "nfs_quota_agent_limits_enforced ") {
				sample = line
			}
		}
		if sample != tc.wantSample {
			t.Errorf("%s: sample = %q, want %q", tc.name, sample, tc.wantSample)
		}
	}
}
