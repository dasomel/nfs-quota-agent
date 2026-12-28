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

// Package metrics provides a Prometheus metrics exporter for the NFS quota agent.
// It collects system-level disk usage, directory quotas, and application status,
// exposing them via an HTTP API endpoint.
package metrics

import (
	"cmp"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/status"
	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// Keep metric declarations here for the dashboard metric-name checker.
const reconcilePhaseHeader = "# HELP nfs_quota_agent_reconcile_phase_duration_seconds Watch reconcile phase duration; skipped phases observe zero; excludes HA standby and full sync\n" +
	"# TYPE nfs_quota_agent_reconcile_phase_duration_seconds histogram\n"

// AgentInfo provides the interface for metrics to query agent state
type AgentInfo interface {
	ReconcilePhaseHistogram() (buckets []float64, counts map[string][]int64, sums map[string]float64, totals map[string]int64)
	BasePath() string
	AppliedQuotaCount() int
	// LivenessOK reports whether the agent process is alive and making
	// progress. It must be independent of the Kubernetes API and the NFS
	// mount so /health never restart-loops on a transient outage a restart
	// wouldn't fix. reason is a short, human-readable explanation.
	LivenessOK() (ok bool, reason string)
	// ReadinessOK reports whether this instance can enforce quotas right
	// now (filesystem detected, quota subsystem available, base path
	// present, initial sync completed and not repeatedly failing). It
	// reflects live state, so it can flip back to not-ready after startup.
	ReadinessOK() (ok bool, reason string)
	// ReconcileQueueDepth returns how many PV keys are currently queued or
	// in flight in the watch path's reconcile queue. The queue persists
	// across watch reconnects (it's created once per watchPVsWithBackoff
	// call, not per connection), so this can be nonzero even mid-reconnect;
	// it's 0 only before the watch loop's first attempt or after final
	// shutdown.
	ReconcileQueueDepth() int
	// ReconcileStats returns cumulative counts/duration for reconcile-queue
	// work processed since process start (never reset): total items
	// processed, how many ended in error, and total wall-clock time spent
	// in ensureQuota across all of them, in seconds.
	ReconcileStats() (total, errors int64, durationSeconds float64)
	// VerificationFailures returns the cumulative count of quota applies
	// whose post-apply read-back verification found the on-disk state
	// didn't match what was requested, since process start (#10) -- a
	// narrower breakdown of ReconcileStats' errors, distinguishing "the
	// apply command itself failed" from "it exited 0 but the filesystem
	// disagreed."
	VerificationFailures() int64
	// UsageAboveLimit returns the cumulative count of applies whose read-back
	// showed more usage than the limit just applied (#311).
	UsageAboveLimit() int64
	// PVStatusCounts returns how many PVs the last completed full sync left
	// in each outcome (#302).
	PVStatusCounts() status.PVStatusCounts
	// VolumeLabels returns, by local directory, the PV and claim the last
	// completed full sync found for it (#302). The map is read only.
	VolumeLabels() map[string]status.VolumeLabels
	// UsageSample returns the last completed usage sample, nil before the
	// first. A scrape formats it and collects nothing itself (#302).
	UsageSample() *status.UsageSample
	// LimitsEnforcement returns whether the export enforces limits; checked
	// is false while that is not known.
	LimitsEnforcement() (enforced, checked bool)
	// LastSuccessfulFullSync returns when the periodic full reconciliation
	// last completed without error, or the zero Time if it never has.
	LastSuccessfulFullSync() time.Time
	// HAActive reports whether this instance currently owns quota
	// enforcement (see agent.QuotaAgent.HAActive). Always true when HA
	// gating is disabled -- most deployments, which have no HA setup at
	// all, will always read active.
	HAActive() bool
	// ShrinkGuardPrimed reports whether the shrink guard's brownfield
	// snapshot (agent.QuotaAgent.priorUsageFromDisk/priorEnforcedFromDisk)
	// has been successfully populated from an on-disk report at least once
	// since process start. False means the guard is fail-open for its
	// brownfield-suspicion check specifically (#93) -- see
	// agent.QuotaAgent.ShrinkGuardPrimed's doc comment.
	ShrinkGuardPrimed() bool
	// ShrinkGuardPrimeFailures returns the cumulative count of failed
	// shrink-guard prime attempts since process start (never reset,
	// including after a later success).
	ShrinkGuardPrimeFailures() int64
	// StorageClassBindingRejections returns the cumulative count of StorageClass
	// binding rejections by reason since process start (#14).
	StorageClassBindingRejections() map[string]int64
	// ReconcileRetryStats returns cumulative reconcile-queue AddRateLimited
	// retry-attempt counts by reason (apply_error, verify_failed,
	// policy_snapshot_pending) since process start, for
	// nfs_quota_agent_reconcile_retries_total{reason} --
	// docs/adr/0002-kubernetes-events-and-retry-metrics.md.
	ReconcileRetryStats() map[string]int64
	// ReconcileBackoffHistogram returns a snapshot of
	// nfs_quota_agent_reconcile_backoff_seconds: the fixed bucket upper
	// bounds (seconds, ascending), their current per-bucket (NOT
	// cumulative) observation counts in the same order, the running sum of
	// observed seconds, and the total observation count.
	ReconcileBackoffHistogram() (buckets []float64, counts []int64, sum float64, count int64)
}

// Collector collects quota metrics for Prometheus
type Collector struct {
	agent      AgentInfo
	version    string
	mu         sync.RWMutex
	lastUpdate time.Time
	metrics    string
}

// StartServer starts the Prometheus metrics server
func StartServer(addr string, agent AgentInfo, version string) {
	collector := &Collector{
		agent:   agent,
		version: version,
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", collector.handleMetrics)
	mux.HandleFunc("/health", collector.handleHealth)
	mux.HandleFunc("/ready", collector.handleReady)

	slog.Info("Starting metrics server", "addr", addr)
	// Timeouts come from util.NewHTTPServer, shared with internal/ui/server.go
	// so neither HTTP listener in this agent can drift out of sync again.
	server := util.NewHTTPServer(addr, mux)
	if err := server.ListenAndServe(); err != nil {
		slog.Error("Metrics server failed", "error", err)
	}
}

func (c *Collector) handleMetrics(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()

	// Update metrics if stale (older than 30 seconds)
	if time.Since(c.lastUpdate) > 30*time.Second {
		c.updateMetrics()
	}
	// D2: Copy the immutable cache before unlocking so live rendering and
	// slow HTTP writes cannot block cache refreshes. Cost: one string copy;
	// escape hatch: keep cache access locked if its representation changes.
	metrics := c.metrics
	c.mu.Unlock()

	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprint(w, metrics, c.usageMetrics(), c.phaseMetrics())
}

// usageMetrics formats the latest usage sample. It is not part of the cached
// text, so usage is as old as the sample and no older.
func (c *Collector) usageMetrics() string {
	var sb strings.Builder
	sample := c.agent.UsageSample()

	var sampledAt int64
	if sample != nil {
		sampledAt = sample.At.Unix()
	}
	sb.WriteString("# HELP nfs_quota_usage_sample_timestamp_seconds Unix time at which the collection of the last completed usage sample started, 0 before the first; disk and directory usage values are as of this time. A collection starts every sync interval unless the previous one is still running; with collections shorter than the interval the values are at most one interval plus one collection old, otherwise as old as the collection is slow; a hung command stops sampling until the agent restarts and NFSQuotaUsageSampleStale reports it\n")
	sb.WriteString("# TYPE nfs_quota_usage_sample_timestamp_seconds gauge\n")
	fmt.Fprintf(&sb, "nfs_quota_usage_sample_timestamp_seconds %d\n\n", sampledAt)
	if sample == nil {
		return sb.String()
	}

	basePath := c.agent.BasePath()
	if diskUsage := sample.Disk; diskUsage != nil {
		sb.WriteString("# HELP nfs_disk_total_bytes Total disk space in bytes\n")
		sb.WriteString("# TYPE nfs_disk_total_bytes gauge\n")
		fmt.Fprintf(&sb, "nfs_disk_total_bytes{path=\"%s\"} %d\n\n", basePath, diskUsage.Total)

		sb.WriteString("# HELP nfs_disk_used_bytes Used disk space in bytes\n")
		sb.WriteString("# TYPE nfs_disk_used_bytes gauge\n")
		fmt.Fprintf(&sb, "nfs_disk_used_bytes{path=\"%s\"} %d\n\n", basePath, diskUsage.Used)

		sb.WriteString("# HELP nfs_disk_available_bytes Available disk space in bytes\n")
		sb.WriteString("# TYPE nfs_disk_available_bytes gauge\n")
		fmt.Fprintf(&sb, "nfs_disk_available_bytes{path=\"%s\"} %d\n\n", basePath, diskUsage.Available)

		sb.WriteString("# HELP nfs_disk_used_percent Disk usage percentage\n")
		sb.WriteString("# TYPE nfs_disk_used_percent gauge\n")
		fmt.Fprintf(&sb, "nfs_disk_used_percent{path=\"%s\"} %.2f\n\n", basePath, diskUsage.UsedPct)
	}

	dirUsages := sample.Dirs
	if len(dirUsages) > 0 {
		writeUsage(&sb, dirUsages, c.agent.VolumeLabels())

		// Summary metrics
		var totalDirs, warningCount, exceededCount int
		for _, du := range dirUsages {
			totalDirs++
			if du.Quota > 0 {
				if du.QuotaPct >= status.ExceededPct {
					exceededCount++
				} else if du.QuotaPct >= status.NearLimitPct {
					warningCount++
				}
			}
		}

		sb.WriteString("# HELP nfs_quota_directories_total Total number of directories with quotas\n")
		sb.WriteString("# TYPE nfs_quota_directories_total gauge\n")
		fmt.Fprintf(&sb, "nfs_quota_directories_total %d\n\n", totalDirs)

		// Unread limits give no count: 0 would read as "none".
		if !sample.ReportFailed {
			sb.WriteString("# HELP nfs_quota_warning_count Number of directories with usage of 90% or more\n")
			sb.WriteString("# TYPE nfs_quota_warning_count gauge\n")
			fmt.Fprintf(&sb, "nfs_quota_warning_count %d\n\n", warningCount)

			sb.WriteString("# HELP nfs_quota_exceeded_count Number of directories with >100%% usage\n")
			sb.WriteString("# TYPE nfs_quota_exceeded_count gauge\n")
			fmt.Fprintf(&sb, "nfs_quota_exceeded_count %d\n\n", exceededCount)
		}
	}

	sb.WriteString("# HELP nfs_quota_report_available Whether the last completed usage sample could read the limits (1) or not (0); while 0 there are no warning or exceeded samples, and a volume whose limit was not read has no limit or percentage sample and apparent file size as used bytes\n")
	sb.WriteString("# TYPE nfs_quota_report_available gauge\n")
	fmt.Fprintf(&sb, "nfs_quota_report_available %d\n\n", boolGauge(!sample.ReportFailed))
	return sb.String()
}

func (c *Collector) updateMetrics() {
	var sb strings.Builder

	// Metadata
	sb.WriteString("# HELP nfs_quota_agent_info Information about the NFS quota agent\n")
	sb.WriteString("# TYPE nfs_quota_agent_info gauge\n")
	fmt.Fprintf(&sb, "nfs_quota_agent_info{version=\"%s\"} 1\n\n", c.version)

	// Applied quotas count
	appliedCount := c.agent.AppliedQuotaCount()

	sb.WriteString("# HELP nfs_quota_applied_total Total number of applied quotas\n")
	sb.WriteString("# TYPE nfs_quota_applied_total gauge\n")
	fmt.Fprintf(&sb, "nfs_quota_applied_total %d\n\n", appliedCount)

	// Reconcile queue (watch path -> ensureQuota pipeline; see
	// internal/agent/reconcile_queue.go)
	sb.WriteString("# HELP nfs_quota_agent_reconcile_queue_depth Number of PV keys currently queued or in flight in the watch-path reconcile queue\n")
	sb.WriteString("# TYPE nfs_quota_agent_reconcile_queue_depth gauge\n")
	fmt.Fprintf(&sb, "nfs_quota_agent_reconcile_queue_depth %d\n\n", c.agent.ReconcileQueueDepth())

	reconcileTotal, reconcileErrors, reconcileDurationSeconds := c.agent.ReconcileStats()

	sb.WriteString("# HELP nfs_quota_agent_reconcile_total Total reconcile-queue items processed since process start\n")
	sb.WriteString("# TYPE nfs_quota_agent_reconcile_total counter\n")
	fmt.Fprintf(&sb, "nfs_quota_agent_reconcile_total %d\n\n", reconcileTotal)

	sb.WriteString("# HELP nfs_quota_agent_reconcile_errors_total Total reconcile-queue items that ended in error since process start\n")
	sb.WriteString("# TYPE nfs_quota_agent_reconcile_errors_total counter\n")
	fmt.Fprintf(&sb, "nfs_quota_agent_reconcile_errors_total %d\n\n", reconcileErrors)

	sb.WriteString("# HELP nfs_quota_agent_reconcile_duration_seconds_sum Cumulative wall-clock time spent in ensureQuota by reconcile-queue workers since process start\n")
	sb.WriteString("# TYPE nfs_quota_agent_reconcile_duration_seconds_sum counter\n")
	fmt.Fprintf(&sb, "nfs_quota_agent_reconcile_duration_seconds_sum %f\n\n", reconcileDurationSeconds)

	sb.WriteString("# HELP nfs_quota_agent_reconcile_retries_total Total reconcile-queue AddRateLimited retry attempts since process start, by reason\n")
	sb.WriteString("# TYPE nfs_quota_agent_reconcile_retries_total counter\n")
	retryStats := c.agent.ReconcileRetryStats()
	retryReasons := make([]string, 0, len(retryStats))
	for reason := range retryStats {
		retryReasons = append(retryReasons, reason)
	}
	sort.Strings(retryReasons)
	for _, reason := range retryReasons {
		fmt.Fprintf(&sb, "nfs_quota_agent_reconcile_retries_total{reason=\"%s\"} %d\n", reason, retryStats[reason])
	}
	sb.WriteString("\n")

	// nfs_quota_agent_reconcile_backoff_seconds is a real Prometheus
	// histogram (cumulative _bucket{le=...} series plus _sum/_count), not
	// the ad hoc gauge/counter lines the rest of this file hand-rolls --
	// scripts/ci/check-dashboard-metrics.py strips the standard _bucket/
	// _sum/_count suffixes before matching a dashboard panel's metric name
	// against this file's # HELP lines, so only the base name needs
	// declaring here despite the exposition text containing all three
	// suffixed series.
	sb.WriteString("# HELP nfs_quota_agent_reconcile_backoff_seconds Rate limiter's computed backoff delay for each reconcile-queue retry (When()'s return value), in seconds\n")
	sb.WriteString("# TYPE nfs_quota_agent_reconcile_backoff_seconds histogram\n")
	buckets, bucketCounts, backoffSum, backoffCount := c.agent.ReconcileBackoffHistogram()
	var cumulative int64
	for i, le := range buckets {
		if i < len(bucketCounts) {
			cumulative += bucketCounts[i]
		}
		fmt.Fprintf(&sb, "nfs_quota_agent_reconcile_backoff_seconds_bucket{le=\"%s\"} %d\n", strconv.FormatFloat(le, 'g', -1, 64), cumulative)
	}
	fmt.Fprintf(&sb, "nfs_quota_agent_reconcile_backoff_seconds_bucket{le=\"+Inf\"} %d\n", backoffCount)
	fmt.Fprintf(&sb, "nfs_quota_agent_reconcile_backoff_seconds_sum %f\n", backoffSum)
	fmt.Fprintf(&sb, "nfs_quota_agent_reconcile_backoff_seconds_count %d\n\n", backoffCount)

	sb.WriteString("# HELP nfs_quota_agent_verification_failures_total Total applies where the quota command succeeded but a read-back of the quota tool's own reported project limit found a mismatch, since process start. Confirms the tool's bookkeeping, not that the target directory's inode is actually bound to that project.\n")
	sb.WriteString("# TYPE nfs_quota_agent_verification_failures_total counter\n")
	fmt.Fprintf(&sb, "nfs_quota_agent_verification_failures_total %d\n\n", c.agent.VerificationFailures())

	sb.WriteString("# HELP nfs_quota_agent_usage_above_limit_total Total applies after which the read-back showed a volume already holding more than its limit, since process start\n")
	sb.WriteString("# TYPE nfs_quota_agent_usage_above_limit_total counter\n")
	fmt.Fprintf(&sb, "nfs_quota_agent_usage_above_limit_total %d\n\n", c.agent.UsageAboveLimit())

	c.writePVStatus(&sb)
	c.writeEnforcement(&sb)

	sb.WriteString("# HELP nfs_quota_agent_last_full_sync_timestamp_seconds Unix timestamp of the last successful periodic full reconciliation (syncAllQuotas); 0 if none has succeeded yet\n")
	sb.WriteString("# TYPE nfs_quota_agent_last_full_sync_timestamp_seconds gauge\n")
	var lastFullSyncUnix int64
	if lastSync := c.agent.LastSuccessfulFullSync(); !lastSync.IsZero() {
		lastFullSyncUnix = lastSync.Unix()
	}
	fmt.Fprintf(&sb, "nfs_quota_agent_last_full_sync_timestamp_seconds %d\n\n", lastFullSyncUnix)

	// HA active/standby state (#11). Always 1 when HA gating is disabled.
	sb.WriteString("# HELP nfs_quota_agent_ha_active Whether this instance currently owns quota enforcement (1) or is HA standby (0); always 1 when HA gating is not configured\n")
	sb.WriteString("# TYPE nfs_quota_agent_ha_active gauge\n")
	haActive := 0
	if c.agent.HAActive() {
		haActive = 1
	}
	fmt.Fprintf(&sb, "nfs_quota_agent_ha_active %d\n\n", haActive)

	// Shrink guard prime state (#93). primed=0 means the brownfield
	// suspicion check (suspectBrownfield in ensureQuotaMutated) is
	// currently fail-open -- an operator watching this metric can tell a
	// transient startup report failure apart from silent, permanent
	// exposure the way the old sync.Once-guarded prime would have left it.
	sb.WriteString("# HELP nfs_quota_agent_shrink_guard_primed Whether the shrink guard's brownfield-suspicion snapshot has been successfully populated from an on-disk report at least once (1) or not yet (0, fail-open for that check)\n")
	sb.WriteString("# TYPE nfs_quota_agent_shrink_guard_primed gauge\n")
	shrinkGuardPrimed := 0
	if c.agent.ShrinkGuardPrimed() {
		shrinkGuardPrimed = 1
	}
	fmt.Fprintf(&sb, "nfs_quota_agent_shrink_guard_primed %d\n\n", shrinkGuardPrimed)

	sb.WriteString("# HELP nfs_quota_agent_shrink_guard_prime_failures_total Cumulative count of failed shrink-guard prime attempts (on-disk report unreadable) since process start\n")
	sb.WriteString("# TYPE nfs_quota_agent_shrink_guard_prime_failures_total counter\n")
	fmt.Fprintf(&sb, "nfs_quota_agent_shrink_guard_prime_failures_total %d\n\n", c.agent.ShrinkGuardPrimeFailures())

	sb.WriteString("# HELP nfs_quota_agent_storage_class_binding_rejections_total Total StorageClass binding rejections by reason\n")
	sb.WriteString("# TYPE nfs_quota_agent_storage_class_binding_rejections_total counter\n")
	scRejections := c.agent.StorageClassBindingRejections()
	if len(scRejections) == 0 {
		fmt.Fprintf(&sb, "nfs_quota_agent_storage_class_binding_rejections_total{reason=\"%s\"} 0\n", "StorageClassBindingPathFallbackRejected")
	} else {
		keys := make([]string, 0, len(scRejections))
		for k := range scRejections {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(&sb, "nfs_quota_agent_storage_class_binding_rejections_total{reason=\"%s\"} %d\n", k, scRejections[k])
		}
	}

	c.metrics = sb.String()
	c.lastUpdate = time.Now()
}

// writeUsage writes the per-directory series, one set for each label set.
//
// D5 (#302): an empty namespace is left out, not written as namespace="". With
// honor_labels Prometheus treats that as the scraped value and drops the
// target's namespace label from the series; an absent label keeps it. pv and
// pvc collide with no target label and are always written.
//
// D6 (#302): directories with no PV and one basename share a label set, and a
// scrape keeps only one sample of a series. The one written has a limit, then
// the highest percentage, usage and path, so a usage alert sees the fullest.
// Cost: the others are not reported, and the series can move from one directory
// to another. Escape hatch: give each directory a PV, or rename it.
func writeUsage(sb *strings.Builder, dirUsages []status.DirUsage, volumes map[string]status.VolumeLabels) {
	series := make(map[string]status.DirUsage, len(dirUsages))
	for _, du := range dirUsages {
		v := volumes[du.Path]
		labels := fmt.Sprintf(`directory="%s",pv="%s",pvc="%s"`,
			escapeLabel(filepath.Base(du.Path)), escapeLabel(v.PV), escapeLabel(v.PVC))
		if v.Namespace != "" {
			labels += fmt.Sprintf(`,namespace="%s"`, escapeLabel(v.Namespace))
		}
		if other, taken := series[labels]; !taken || fuller(du, other) {
			series[labels] = du
		}
	}
	keys := slices.Sorted(maps.Keys(series))

	const source = "; pv, pvc and namespace follow the last successful full sync\n"
	sb.WriteString("# HELP nfs_quota_used_bytes Used space by directory in bytes" + source)
	sb.WriteString("# TYPE nfs_quota_used_bytes gauge\n")
	for _, k := range keys {
		fmt.Fprintf(sb, "nfs_quota_used_bytes{%s} %d\n", k, series[k].Used)
	}
	sb.WriteString("\n")

	sb.WriteString("# HELP nfs_quota_limit_bytes Quota limit by directory in bytes" + source)
	sb.WriteString("# TYPE nfs_quota_limit_bytes gauge\n")
	for _, k := range keys {
		if du := series[k]; du.Quota > 0 {
			fmt.Fprintf(sb, "nfs_quota_limit_bytes{%s} %d\n", k, du.Quota)
		}
	}
	sb.WriteString("\n")

	sb.WriteString("# HELP nfs_quota_used_percent Quota usage percentage by directory" + source)
	sb.WriteString("# TYPE nfs_quota_used_percent gauge\n")
	for _, k := range keys {
		if du := series[k]; du.Quota > 0 {
			fmt.Fprintf(sb, "nfs_quota_used_percent{%s} %.2f\n", k, du.QuotaPct)
		}
	}
	sb.WriteString("\n")
}

// fuller says which of two directories sharing a label set is reported (D6).
func fuller(a, b status.DirUsage) bool {
	return cmp.Or(
		cmp.Compare(boolGauge(a.Quota > 0), boolGauge(b.Quota > 0)),
		cmp.Compare(a.QuotaPct, b.QuotaPct),
		cmp.Compare(a.Used, b.Used),
		cmp.Compare(b.Path, a.Path),
	) > 0
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

// escapeLabel makes a directory name, which may hold any byte but '/' and NUL,
// a valid label value: one invalid one fails the whole scrape.
func escapeLabel(v string) string {
	return labelEscaper.Replace(strings.ToValidUTF8(v, "\uFFFD"))
}

// writePVStatus writes all three statuses every time, so an expression on
// failed never meets a missing series; reasons only when they have PVs.
func (c *Collector) writePVStatus(sb *strings.Builder) {
	counts := c.agent.PVStatusCounts()
	sb.WriteString("# HELP nfs_quota_agent_pv_status PVs by the outcome this agent reached in its last completed full sync (changes in between show at the next one); PVs it skips (not managed, no directory here, HA standby) are not counted\n")
	sb.WriteString("# TYPE nfs_quota_agent_pv_status gauge\n")
	const series = "nfs_quota_agent_pv_status{status=\"%s\",reason=\"%s\"} %d\n"
	fmt.Fprintf(sb, series, "pending", "", counts.Pending)
	fmt.Fprintf(sb, series, "applied", "", counts.Applied)
	fmt.Fprintf(sb, series, "failed", "", 0)
	for _, reason := range slices.Sorted(maps.Keys(counts.Failed)) {
		if counts.Failed[reason] > 0 {
			fmt.Fprintf(sb, series, "failed", reason, counts.Failed[reason])
		}
	}
	sb.WriteString("\n")
}

// writeEnforcement follows shrink_guard_primed in saying whether the state is
// known at all, and has no limits_enforced sample until it is.
func (c *Collector) writeEnforcement(sb *strings.Builder) {
	enforced, checked := c.agent.LimitsEnforcement()
	sb.WriteString("# HELP nfs_quota_agent_limits_enforcement_checked Whether the latest check could decide if limits are enforced on the export (1) or not (0: not asked yet, undecided, or HA standby)\n")
	sb.WriteString("# TYPE nfs_quota_agent_limits_enforcement_checked gauge\n")
	fmt.Fprintf(sb, "nfs_quota_agent_limits_enforcement_checked %d\n\n", boolGauge(checked))
	sb.WriteString("# HELP nfs_quota_agent_limits_enforced Whether the latest enforcement check says limits are enforced on the export (1) or not (0); no sample while it could not decide\n")
	sb.WriteString("# TYPE nfs_quota_agent_limits_enforced gauge\n")
	if checked {
		fmt.Fprintf(sb, "nfs_quota_agent_limits_enforced %d\n", boolGauge(enforced))
	}
	sb.WriteString("\n")
}

func boolGauge(v bool) int {
	if v {
		return 1
	}
	return 0
}

// handleHealth serves the liveness probe: is the process wedged? It never
// consults the Kubernetes API or the NFS mount (see AgentInfo.LivenessOK).
func (c *Collector) handleHealth(w http.ResponseWriter, r *http.Request) {
	ok, reason := c.agent.LivenessOK()
	writeProbeResult(w, ok, reason)
}

// handleReady serves the readiness probe: can this instance enforce quotas
// right now? Reflects live state, so it can go non-ready after startup.
func (c *Collector) handleReady(w http.ResponseWriter, r *http.Request) {
	ok, reason := c.agent.ReadinessOK()
	writeProbeResult(w, ok, reason)
}

// writeProbeResult writes a plain-text probe response: 200 with "ok" (or a
// short status) when healthy, 503 with the failing reason otherwise.
// Kubernetes probes only look at the status code; the body is for humans.
func writeProbeResult(w http.ResponseWriter, ok bool, reason string) {
	status := http.StatusOK
	if !ok {
		status = http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	fmt.Fprintln(w, reason)
}
