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

// Package ui implements the web-based dashboard and API handlers for the NFS quota agent.
// It serves an HTML5 interface displaying disk usage, quota statistics, namespace policies,
// audit logs, historical trends, and orphaned directory management.
package ui

import (
	"bytes"
	"cmp"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/history"
	"github.com/dasomel/nfs-quota-agent/internal/policy"
	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/quotapolicy"
	"github.com/dasomel/nfs-quota-agent/internal/status"
	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// AgentInterface provides the interface UI needs from the agent
type AgentInterface interface {
	EnableAutoCleanup() bool
	CleanupDryRun() bool
	OrphanGracePeriod() time.Duration
	CleanupInterval() time.Duration
	EnablePolicy() bool
	GetOrphans(ctx context.Context) []OrphanInfo
	// ListOrphans is GetOrphans that also reports a failed scan.
	ListOrphans(ctx context.Context) ([]OrphanInfo, error)
	RemoveOrphan(orphan OrphanInfo) error
	AuditLogger() *audit.Logger
	// ProjectsFile/ProjidFile return the agent's configured
	// /etc/projects, /etc/projid paths -- see projectFiles below.
	ProjectsFile() string
	ProjidFile() string
	// HAActive reports whether this instance currently owns quota
	// enforcement (see agent.QuotaAgent.HAActive, #11). Always true when
	// HA gating is disabled. Checked before a destructive orphan-delete
	// action so the UI can refuse with an honest 409 instead of letting
	// RemoveOrphan's own gate return agent.ErrHAStandby as a generic 500 --
	// agent -> ui is the only allowed import direction, so that sentinel
	// can't be checked by type from this package.
	HAActive() bool
}

// OrphanInfo represents an orphaned directory
type OrphanInfo struct {
	Path      string    `json:"path"`
	DirName   string    `json:"dirName"`
	Size      uint64    `json:"size"`
	SizeStr   string    `json:"sizeStr"`
	FirstSeen time.Time `json:"firstSeen"`
	Age       string    `json:"age"`
	CanDelete bool      `json:"canDelete"`
	// InvalidName marks a path the deletion routes cannot be sent (D37, D38).
	InvalidName bool `json:"invalidName,omitempty"`
}

// PVInfo contains PV and PVC binding information
type PVInfo struct {
	PVName      string
	PVCName     string
	Namespace   string
	Phase       string
	NfsPath     string
	Capacity    string
	IsBound     bool
	QuotaStatus string

	QuotaStatusReason  string
	EnforcedLimitBytes uint64
	// Fallback marks a path mapped by basename only (pvpath.LocalPath.Fallback).
	Fallback bool
	// Outside marks a PV whose mapped path is not under the base path (or that
	// has no NFS path). Such a path is never shown or joined to a directory.
	Outside bool
}

// pvListing is the outcome of one PV listing, grouped by local path. Readers
// must not modify it.
type pvListing struct {
	byPath map[string][]*PVInfo
	failed bool
	at     time.Time
}

// pvFlight is one List in progress; result is set before done is closed.
type pvFlight struct {
	done   chan struct{}
	result pvListing
}

// D22: /api/status and /api/quotas are fetched together on every refresh, so
// they share one PV listing. PV data on the page is at most this much older
// than the cluster's (the UI never writes PVs, so nothing invalidates it).
//
// D26: concurrent callers share one List and its result, error included, and
// no lock is held while it runs. The List keeps the first caller's context
// values but not its cancellation, so a closed tab does not fail the others;
// pvListTimeout bounds it instead (below the server's 30s write timeout). A
// failure is cached for pvListingErrorTTL so a failing API server is not asked
// by every request. Cost: recovery shows up to that much later.
const (
	pvListingTTL      = 3 * time.Second
	pvListingErrorTTL = 2 * time.Second
	pvListTimeout     = 5 * time.Second
)

// FileInfo represents a file or directory entry
type FileInfo struct {
	Name    string `json:"name"`
	Size    int64  `json:"size"`
	SizeStr string `json:"sizeStr"`
	IsDir   bool   `json:"isDir"`
}

// Options configures the UI server
type Options struct {
	Addr          string
	BasePath      string
	NfsServerPath string
	AuditLogPath  string
	AuthToken     string
	Client        kubernetes.Interface
	Agent         AgentInterface
	HistoryStore  *history.Store
	// DynamicClient backs /api/quota-policies (see #13's REST-facade
	// acceptance item). nil (the default, and always nil for the
	// standalone `ui` subcommand, which has no Kubernetes client at all)
	// degrades that endpoint to enabled:false/an empty list, the same
	// degrade-gracefully convention handleAPIPolicies already uses for a
	// nil Client. Deliberately the same *dynamic.Interface main.go
	// constructs for the agent when --enable-quota-policy is set, not a
	// second one — its presence/absence here is what "enabled" means for
	// this endpoint, with no separate flag to keep in sync.
	DynamicClient dynamic.Interface
}

// Server serves the web UI
type Server struct {
	basePath      string
	nfsServerPath string
	addr          string
	auditLogPath  string
	authToken     string
	client        kubernetes.Interface
	agent         AgentInterface
	historyStore  *history.Store
	dynamicClient dynamic.Interface

	now func() time.Time // test clock for the rejection log; nil means time.Now

	rejectMu         sync.Mutex
	lastRejectLog    time.Time
	rejectSuppressed int

	pvMu      sync.Mutex // guards pvCache and pvPending; never held across a List
	pvCache   pvListing
	pvPending *pvFlight
	pvTimeout time.Duration // test override of pvListTimeout

	cleanupRuns cleanupRuns // D33: results of recent listed deletions

	decodeOnce  sync.Once
	decodeSlots chan struct{} // D36: listed-deletion bodies being decoded
}

// D11: unauthenticated callers control how often a rejection happens and how
// long its method and path are, so both are bounded: one line per interval (the
// next one reports how many were left out) and truncated values. Cost: the
// remote and path of a suppressed rejection are not logged, and the count waits
// for the next rejection.
const (
	rejectLogInterval  = 10 * time.Second
	rejectLogMethodMax = 16
	rejectLogPathMax   = 128
)

// StartServer starts the web UI server with the given options
func StartServer(opts Options) error {
	ui := &Server{
		basePath:      opts.BasePath,
		nfsServerPath: opts.NfsServerPath,
		addr:          opts.Addr,
		auditLogPath:  opts.AuditLogPath,
		authToken:     opts.AuthToken,
		client:        opts.Client,
		agent:         opts.Agent,
		historyStore:  opts.HistoryStore,
		dynamicClient: opts.DynamicClient,
	}

	// D2: no token still means no authentication (compatibility with existing
	// installs); say so once instead of failing. Never log the token itself.
	if ui.authToken == "" {
		slog.Warn("Dashboard API is unauthenticated; set NFS_QUOTA_UI_AUTH_TOKEN (chart: webUI.auth.existingSecret) to require a bearer token")
	}

	slog.Info("Starting Web UI", "addr", opts.Addr, "url", fmt.Sprintf("http://localhost%s", opts.Addr))
	server := util.NewHTTPServer(opts.Addr, ui.routes())
	return server.ListenAndServe()
}

// routes registers the page and the API handlers.
func (ui *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", ui.handleIndex)
	mux.HandleFunc("/api/status", ui.authMiddleware(ui.handleAPIStatus))
	mux.HandleFunc("/api/quotas", ui.authMiddleware(ui.handleAPIQuotas))
	mux.HandleFunc("/api/audit", ui.authMiddleware(ui.handleAPIAudit))
	mux.HandleFunc("/api/config", ui.authMiddleware(ui.handleAPIConfig))
	mux.HandleFunc("/api/orphans", ui.authMiddleware(ui.handleAPIOrphans))
	mux.HandleFunc("/api/orphans/delete", ui.authMiddleware(ui.handleAPIOrphansDelete))
	mux.HandleFunc("/api/orphans/delete-listed", ui.authMiddleware(ui.handleAPIOrphansDeleteListed))
	mux.HandleFunc("/api/orphans/scan", ui.authMiddleware(ui.handleAPIOrphansScan))
	mux.HandleFunc("/api/orphans/cleanup", ui.authMiddleware(ui.handleAPIOrphansCleanup))
	mux.HandleFunc("/api/history", ui.authMiddleware(ui.handleAPIHistory))
	mux.HandleFunc("/api/history/stats", ui.authMiddleware(ui.handleAPIHistoryStats))
	mux.HandleFunc("/api/trends", ui.authMiddleware(ui.handleAPITrends))
	mux.HandleFunc("/api/policies", ui.authMiddleware(ui.handleAPIPolicies))
	mux.HandleFunc("/api/violations", ui.authMiddleware(ui.handleAPIViolations))
	mux.HandleFunc("/api/quota-policies", ui.authMiddleware(ui.handleAPIQuotaPolicies))
	mux.HandleFunc("/api/files", ui.authMiddleware(ui.handleAPIFiles))
	mux.HandleFunc("/api/quota-reasons", ui.authMiddleware(ui.handleAPIQuotaReasons))

	// D7: refuse cross-origin browser writes (CSRF). Without a token, any page
	// the operator visits could otherwise POST a cleanup or delete. GET, HEAD,
	// OPTIONS and non-browser clients (no Origin/Sec-Fetch-Site) pass.
	protection := http.NewCrossOriginProtection()
	// D12: the page parses every API reply as JSON, so the refusal is JSON too,
	// in the same shape as the 401. Not logged.
	protection.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "cross-origin request refused"})
	}))
	return protection.Handler(compressAnswers(mux))
}

func (ui *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	// D10: no framing (clickjacking of the delete buttons). Only frame-ancestors,
	// because the page relies on inline script and style.
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	fmt.Fprint(w, dashboardHTML)
}

// projectFiles returns the projects/projid paths GetDirUsages should read
// project name/ID -> path mappings from. Prefers the agent's configured
// paths (present whenever the UI is embedded in the main daemon); falls
// back to the standard locations for the standalone `nfs-quota-agent ui`
// subcommand, which has no agent (and no Kubernetes client of any kind).
func (ui *Server) projectFiles() (projectsFile, projidFile string) {
	if ui.agent != nil {
		return ui.agent.ProjectsFile(), ui.agent.ProjidFile()
	}
	return "/etc/projects", "/etc/projid"
}

func (ui *Server) handleAPIStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	fsType, detectErr := quota.DetectFSType(ui.basePath)
	diskUsage, err := status.GetDiskUsage(ui.basePath)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	projectsFile, projidFile := ui.projectFiles()
	dirUsages, unknown, err := status.ReadDirUsages(ui.basePath, fsType, projectsFile, projidFile)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	var totalUsed, totalQuota uint64
	var warningCount, exceededCount, okCount, quotaDirs int

	for _, du := range dirUsages {
		totalUsed += du.Used
		totalQuota += du.Quota
		if du.Quota > 0 {
			quotaDirs++
			if du.QuotaPct >= 100 {
				exceededCount++
			} else if du.QuotaPct >= 90 {
				warningCount++
			} else {
				okCount++
			}
		}
	}

	// haActive mirrors AgentInterface.HAActive() as-is: true both when this
	// instance owns quota enforcement AND when HA gating is disabled
	// entirely (see the method's doc comment). The dashboard only ever
	// renders a badge for the false case -- standby -- since a permanent
	// "Active" badge would be meaningless noise on the majority of
	// deployments that don't use HA at all; see the standalone-`ui` note
	// on the nil check below.
	haActive := ui.agent == nil || ui.agent.HAActive()

	// Counted over the same rows /api/quotas returns, so failed volumes whose
	// directory is gone are included.
	pvMap, pvStatusAvailable := ui.listPVInfo(r.Context())
	// A client that could not list is not the same as no client.
	pvUnread := ui.client != nil && !pvStatusAvailable
	quotaStatusCounts := map[string]int{"applied": 0, "pending": 0, quotaStatusFailed: 0, "unknown": 0}
	for _, row := range quotaRows(dirUsages, pvMap, unknown != nil, pvUnread) {
		if pvUnread || row["pvName"] == "" {
			continue
		}
		st, _ := row["quotaStatus"].(string)
		if _, ok := quotaStatusCounts[st]; !ok {
			st = "unknown"
		}
		quotaStatusCounts[st]++
	}

	response := map[string]interface{}{
		"timestamp":  time.Now().Format(time.RFC3339),
		"path":       ui.basePath,
		"filesystem": fsType,
		"fsType":     fsType,
		"haActive":   haActive,
		// false means apply failures cannot be seen (no Kubernetes client, or
		// listing PVs failed), not that there are none.
		"pvStatusAvailable": pvStatusAvailable,
		"disk": map[string]interface{}{
			"total":        diskUsage.Total,
			"used":         diskUsage.Used,
			"available":    diskUsage.Available,
			"usedPct":      diskUsage.UsedPct,
			"totalStr":     util.FormatBytes(int64(diskUsage.Total)),
			"usedStr":      util.FormatBytes(int64(diskUsage.Used)),
			"availableStr": util.FormatBytes(int64(diskUsage.Available)),
		},
		"summary": map[string]interface{}{
			"totalDirectories": len(dirUsages),
			"totalUsed":        totalUsed,
			"totalQuota":       totalQuota,
			"totalUsedStr":     util.FormatBytes(int64(totalUsed)),
			"totalQuotaStr":    util.FormatBytes(int64(totalQuota)),
			"okCount":          okCount,
			"warningCount":     warningCount,
			"exceededCount":    exceededCount,

			"quotaDirectories":  quotaDirs,
			"quotaStatusCounts": quotaStatusCounts,
			"failedCount":       quotaStatusCounts[quotaStatusFailed],
		},
	}

	// Written only as false, like the rows' pvKnown.
	if pvUnread {
		response["pvKnown"] = false
		summary := response["summary"].(map[string]interface{})
		summary["failedCount"], summary["quotaStatusCounts"] = nil, nil
	}

	// false means the limits are not known, not that there are none: what
	// depends on them is null.
	response["quotaReportAvailable"] = unknown == nil
	if unknown != nil {
		unknown.SetDetectError(detectErr)
		response["quotaReportCause"] = unknown.Cause
		response["quotaReportError"] = unknown.Detail()
		summary := response["summary"].(map[string]interface{})
		for _, k := range []string{"totalQuota", "okCount", "warningCount", "exceededCount", "quotaDirectories"} {
			summary[k] = nil
		}
		summary["totalQuotaStr"] = "-"
	}

	_ = json.NewEncoder(w).Encode(response)
}

// listPVInfo returns the PVs by local path, and whether they could be listed at
// all. Each path's PVs are in display order: direct mappings before basename
// fallbacks, then by name.
func (ui *Server) listPVInfo(ctx context.Context) (map[string][]*PVInfo, bool) {
	if ui.client == nil {
		return nil, false
	}

	ui.pvMu.Lock()
	if c := ui.pvCache; !c.at.IsZero() {
		ttl := pvListingTTL
		if c.failed {
			ttl = pvListingErrorTTL
		}
		if ui.clock().Sub(c.at) < ttl {
			ui.pvMu.Unlock()
			return c.byPath, !c.failed
		}
	}
	flight := ui.pvPending
	if flight == nil {
		flight = &pvFlight{done: make(chan struct{})}
		ui.pvPending = flight
		go ui.runPVList(context.WithoutCancel(ctx), flight)
	}
	ui.pvMu.Unlock()

	select {
	case <-flight.done:
		return flight.result.byPath, !flight.result.failed
	case <-ctx.Done():
		return nil, false
	}
}

func (ui *Server) clock() time.Time {
	if ui.now != nil {
		return ui.now()
	}
	return time.Now()
}

func (ui *Server) runPVList(ctx context.Context, flight *pvFlight) {
	timeout := pvListTimeout
	if ui.pvTimeout > 0 {
		timeout = ui.pvTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	byPath, err := ui.fetchPVInfo(ctx)
	if err != nil {
		slog.Warn("Failed to list PVs for UI", "error", err)
	}
	flight.result = pvListing{byPath: byPath, failed: err != nil, at: ui.clock()}

	ui.pvMu.Lock()
	ui.pvCache, ui.pvPending = flight.result, nil
	ui.pvMu.Unlock()
	close(flight.done)
}

func (ui *Server) fetchPVInfo(ctx context.Context) (map[string][]*PVInfo, error) {
	pvList, err := ui.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, err
	}

	byPath := make(map[string][]*PVInfo)
	for _, pv := range pvList.Items {
		nfsPath := pvpath.NFSPath(&pv)
		if nfsPath == "" && pv.Annotations[annotationQuotaStatus] != quotaStatusFailed {
			continue
		}

		// D23: the same mapping the agent applies quotas with (pvpath.ToLocal).
		// A result outside the base path (".." in the PV's path) is kept only so
		// that a failure is still reported, without a path.
		local := pvpath.ToLocal(nfsPath, ui.nfsServerPath, ui.basePath)

		info := &PVInfo{
			PVName:  pv.Name,
			NfsPath: nfsPath,
			Phase:   string(pv.Status.Phase),
			IsBound: pv.Status.Phase == v1.VolumeBound,

			Fallback: local.Fallback,
			Outside:  nfsPath == "" || !pvpath.Contains(ui.basePath, local.Path),
		}

		if pv.Annotations != nil {
			info.QuotaStatus = pv.Annotations[annotationQuotaStatus]
			info.QuotaStatusReason = pv.Annotations[annotationQuotaStatusReason]
			// Anything but a plain non-negative integer counts as absent.
			info.EnforcedLimitBytes, _ = strconv.ParseUint(pv.Annotations[annotationEnforcedLimitBytes], 10, 63)
		}

		if capacity, ok := pv.Spec.Capacity[v1.ResourceStorage]; ok {
			info.Capacity = capacity.String()
		}

		if pv.Spec.ClaimRef != nil {
			info.PVCName = pv.Spec.ClaimRef.Name
			info.Namespace = pv.Spec.ClaimRef.Namespace
		}

		byPath[local.Path] = append(byPath[local.Path], info)
	}

	for _, infos := range byPath {
		sort.Slice(infos, func(i, j int) bool {
			return pvpath.Precedes(v1.PersistentVolumePhase(infos[i].Phase), infos[i].Fallback, infos[i].PVName,
				v1.PersistentVolumePhase(infos[j].Phase), infos[j].Fallback, infos[j].PVName)
		})
	}

	return byPath, nil
}

func (ui *Server) handleAPIQuotas(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	fsType, _ := quota.DetectFSType(ui.basePath)
	projectsFile, projidFile := ui.projectFiles()
	dirUsages, unknown, err := status.ReadDirUsages(ui.basePath, fsType, projectsFile, projidFile)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// D47: a failed list still answers 200 with what the disk says; each row is
	// marked pvKnown:false, and the header says it for an answer with no row.
	// The server does not serve the previous listing: the page remembers the PV
	// fields itself (D48). Cost: other clients get no PV data, and failed volumes
	// without a directory are missing. Escape hatch: kubectl get pv.
	pvMap, available := ui.listPVInfo(r.Context())
	pvUnread := ui.client != nil && !available
	if pvUnread {
		w.Header().Set("X-NFS-Quota-PV-Known", "false")
	}

	sortDirUsages(dirUsages)

	_ = json.NewEncoder(w).Encode(quotaRows(dirUsages, pvMap, unknown != nil, pvUnread))
}

// sortDirUsages orders directories with a quota first, by share used, then the
// rest by size; the path settles ties. The dashboard reloads on a timer, so the
// order must be total: comparing a quota share with a size is not transitive.
func sortDirUsages(usages []status.DirUsage) {
	slices.SortFunc(usages, func(a, b status.DirUsage) int {
		hasA, hasB := a.Quota > 0, b.Quota > 0
		switch {
		case hasA != hasB:
			if hasA {
				return -1
			}
			return 1
		case hasA:
			return cmp.Or(cmp.Compare(b.QuotaPct, a.QuotaPct), cmp.Compare(a.Path, b.Path))
		}
		return cmp.Or(cmp.Compare(b.Used, a.Used), cmp.Compare(a.Path, b.Path))
	})
}

// quotaRows builds one row per directory, joined with its first PV, plus one row
// per failed PV that no directory row stands for. unread says the limits could
// not all be read, pvUnread that the PVs could not be listed.
func quotaRows(dirUsages []status.DirUsage, pvMap map[string][]*PVInfo, unread, pvUnread bool) []map[string]interface{} {
	quotas := []map[string]interface{}{}
	listed := make(map[*PVInfo]bool, len(dirUsages))
	for _, du := range dirUsages {
		st := "no_quota"
		if du.Quota > 0 {
			if du.QuotaPct >= 100 {
				st = "exceeded"
			} else if du.QuotaPct >= 90 {
				st = "warning"
			} else {
				st = "ok"
			}
		}

		entry := map[string]interface{}{
			"directory":  filepath.Base(du.Path),
			"path":       du.Path,
			"used":       du.Used,
			"usedStr":    util.FormatBytes(int64(du.Used)),
			"quota":      du.Quota,
			"quotaStr":   util.FormatBytes(int64(du.Quota)),
			"usedPct":    du.QuotaPct,
			"status":     st,
			"usageKnown": true,
		}
		var first *PVInfo
		for _, info := range pvMap[du.Path] {
			if !info.Outside {
				first = info
				listed[info] = true
				break
			}
		}
		// limitKnown is written only as false; used is then the apparent size.
		if du.LimitUnknown {
			entry["status"], entry["limitKnown"] = "unknown", false
			entry["quota"], entry["quotaStr"], entry["usedPct"] = nil, "-", nil
		}
		addPVFields(entry, first)
		// pvKnown is written only as false; what a PV would say is then null.
		if pvUnread {
			entry["pvKnown"], entry["pvStatus"] = false, "unknown"
			for _, k := range []string{"pvName", "pvPhase", "pvcName", "namespace", "isBound", "quotaStatus", "quotaStatusReason", "enforcedLimitBytes"} {
				entry[k] = nil
			}
		}
		entry["sharedPath"] = false
		quotas = append(quotas, entry)
	}

	// D19: every failed PV gets exactly one row, or the dashboard never shows
	// it: its directory may be gone (FilesystemUnavailable means exactly that),
	// or another PV on the same path may own the directory row.
	type failedPV struct {
		path   string
		info   *PVInfo
		shared bool
	}
	var missing []failedPV
	for path, infos := range pvMap {
		for _, info := range infos {
			if info.QuotaStatus == quotaStatusFailed && !listed[info] {
				missing = append(missing, failedPV{path, info, len(infos) > 1 && !info.Outside})
			}
		}
	}
	sort.Slice(missing, func(i, j int) bool { return missing[i].info.PVName < missing[j].info.PVName })
	for _, m := range missing {
		directory, path := filepath.Base(m.path), m.path
		if m.info.Outside {
			directory, path = "", ""
		}
		// usageKnown false: the page shows dashes and keeps the row out of the
		// charts, so a shared directory is not counted twice.
		entry := map[string]interface{}{
			"directory":  directory,
			"path":       path,
			"used":       uint64(0),
			"usedStr":    "-",
			"quota":      uint64(0),
			"quotaStr":   "-",
			"usedPct":    float64(0),
			"status":     "no_quota",
			"usageKnown": false,
			"sharedPath": m.shared,
		}
		// Without a directory there is no row to say "no quota" about.
		if unread {
			entry["status"], entry["limitKnown"] = "unknown", false
			entry["quota"], entry["usedPct"] = nil, nil
		}
		addPVFields(entry, m.info)
		quotas = append(quotas, entry)
	}
	return quotas
}

func addPVFields(entry map[string]interface{}, pvInfo *PVInfo) {
	known := pvInfo != nil
	entry["pvStatus"] = "bound"
	if !known {
		pvInfo = &PVInfo{}
		entry["pvStatus"] = "orphaned"
	}
	entry["pvName"] = pvInfo.PVName
	entry["pvPhase"] = pvInfo.Phase
	entry["pvcName"] = pvInfo.PVCName
	entry["namespace"] = pvInfo.Namespace
	entry["isBound"] = pvInfo.IsBound
	entry["quotaStatus"] = pvInfo.QuotaStatus
	entry["quotaStatusReason"] = pvInfo.QuotaStatusReason
	entry["enforcedLimitBytes"] = pvInfo.EnforcedLimitBytes
	entry["enforcedLimitStr"] = ""
	if pvInfo.EnforcedLimitBytes > 0 {
		entry["enforcedLimitStr"] = util.FormatBytes(int64(pvInfo.EnforcedLimitBytes))
	}
}

// maxAuditEntries is the most /api/audit answers with. The page's largest
// choice is the same number (TestAuditViewOffersWhatTheServerAnswers).
const maxAuditEntries = 1000

func (ui *Server) handleAPIAudit(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	action := r.URL.Query().Get("action")
	failsOnly := r.URL.Query().Get("fails_only") == "true"
	limitStr := r.URL.Query().Get("limit")
	limit := 100
	if limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 {
			limit = l
			if limit > maxAuditEntries {
				limit = maxAuditEntries
			}
		}
	}

	pv := r.URL.Query().Get("pv")
	namespace := r.URL.Query().Get("namespace")
	path := r.URL.Query().Get("path")
	startTimeStr := r.URL.Query().Get("start_time")
	endTimeStr := r.URL.Query().Get("end_time")

	var startTime, endTime time.Time
	var err error
	if startTimeStr != "" {
		startTime, err = time.Parse(time.RFC3339, startTimeStr)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid start_time, must be RFC3339"})
			return
		}
	}
	if endTimeStr != "" {
		endTime, err = time.Parse(time.RFC3339, endTimeStr)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid end_time, must be RFC3339"})
			return
		}
	}

	filter := audit.Filter{
		Action:    audit.Action(action),
		OnlyFails: failsOnly,
		PVName:    pv,
		Namespace: namespace,
		Path:      path,
		StartTime: startTime,
		EndTime:   endTime,
	}

	entries, skipped, err := audit.QueryLog(ui.auditLogPath, filter)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error":   err.Error(),
			"entries": []audit.Entry{},
		})
		return
	}

	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}

	for i, j := 0, len(entries)-1; i < j; i, j = i+1, j-1 {
		entries[i], entries[j] = entries[j], entries[i]
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"total":   len(entries),
		"entries": entries,
		"skipped": skipped, // unreadable lines in the log file
	})
}

func (ui *Server) handleAPIConfig(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	config := map[string]interface{}{
		"auditEnabled":   ui.auditLogPath != "",
		"cleanupEnabled": ui.agent != nil && ui.agent.EnableAutoCleanup(),
		"historyEnabled": ui.historyStore != nil,
		"policyEnabled":  ui.agent != nil && ui.agent.EnablePolicy(),
		// quotaPolicyEnabled mirrors handleAPIQuotaPolicies' own gate: see
		// the DynamicClient doc comment on Options -- its presence/absence
		// is what "enabled" means for that endpoint, so there is no
		// separate flag to keep in sync here.
		"quotaPolicyEnabled": ui.dynamicClient != nil,
	}
	_ = json.NewEncoder(w).Encode(config)
}

func (ui *Server) handleAPIQuotaReasons(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(reasonCatalogue)
}

func (ui *Server) handleAPIOrphans(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if ui.agent == nil || ui.client == nil {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"orphans": []OrphanInfo{},
			"config": map[string]interface{}{
				"enabled":     false,
				"dryRun":      true,
				"gracePeriod": "24h",
			},
		})
		return
	}

	// A failed scan is not an empty list: after a lost deletion answer an empty
	// one would read as "all deleted".
	orphans, err := ui.agent.ListOrphans(r.Context())
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	// D37: JSON replaces bytes that are not UTF-8, so the page could not send such
	// a path back and, worse, might name a different directory with the
	// replaced one; a name that really holds U+FFFD is that different one. It is marked and the page does not offer to delete it.
	// Cost: removed on the host, or by the automatic cleanup.
	for i := range orphans {
		orphans[i].InvalidName = unnameablePath(orphans[i].Path)
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"orphans": orphans,
		"count":   len(orphans),
		"config": map[string]interface{}{
			"enabled":     ui.agent.EnableAutoCleanup(),
			"dryRun":      ui.agent.CleanupDryRun(),
			"gracePeriod": ui.agent.OrphanGracePeriod().String(),
			"interval":    ui.agent.CleanupInterval().String(),
		},
	})
}

func (ui *Server) handleAPIOrphansDelete(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "method not allowed"})
		return
	}

	if ui.agent == nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "agent not available"})
		return
	}

	if !ui.agent.EnableAutoCleanup() {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "cleanup is not enabled"})
		return
	}

	if ui.agent.CleanupDryRun() {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "deletion not allowed in dry-run mode"})
		return
	}

	// RemoveOrphan itself also refuses (returning agent.ErrHAStandby) when
	// standby, but agent isn't importable here (agent -> ui is the only
	// allowed direction; see AGENTS.md's "three placements" note) so that
	// sentinel can't be checked by type from this package. Checking
	// HAActive() directly gives the same refusal with an honest status
	// code (409, not RemoveOrphan's generic-error 500) and message instead
	// of round-tripping into RemoveOrphan just to get the same answer.
	if !ui.agent.HAActive() {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "this instance is HA standby; quota mutation refused"})
		return
	}

	var req struct {
		Path string `json:"path"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
		return
	}

	if req.Path == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "path is required"})
		return
	}

	if unnameablePath(req.Path) {
		writeError(w, http.StatusBadRequest, unnameablePathError)
		return
	}

	orphans, err := ui.agent.ListOrphans(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	var targetOrphan *OrphanInfo
	for _, o := range orphans {
		if o.Path == req.Path {
			targetOrphan = &o
			break
		}
	}

	if targetOrphan == nil {
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "orphan not found"})
		return
	}

	// Same rule as handleAPIOrphansCleanup and the background
	// cleanupOrphans loop: an orphan still inside --orphan-grace-period
	// (CanDelete false) is never deleted. The dashboard's Delete Selected
	// button calls this endpoint once per ticked row, so without this check
	// ticking a row bypassed the grace period.
	if !targetOrphan.CanDelete {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "orphan is still within its grace period"})
		return
	}

	if err := ui.agent.RemoveOrphan(*targetOrphan); err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	if logger := ui.agent.AuditLogger(); logger != nil {
		logger.LogCleanup(targetOrphan.Path, targetOrphan.DirName, 0, nil)
	}

	slog.Info("Orphan deleted via UI", "path", req.Path, "size", targetOrphan.SizeStr)

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"deleted": targetOrphan,
	})
}

func (ui *Server) handleAPIHistory(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if ui.historyStore == nil {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"enabled": false,
			"history": []history.UsageHistory{},
		})
		return
	}

	path := r.URL.Query().Get("path")
	if path == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "path is required"})
		return
	}

	periodStr := r.URL.Query().Get("period")
	startStr := r.URL.Query().Get("start")
	endStr := r.URL.Query().Get("end")

	var start, end time.Time

	switch {
	case startStr != "" || endStr != "":
		// Explicit start/end win over period, but only make sense supplied together.
		if startStr == "" || endStr == "" {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "start and end must both be provided together"})
			return
		}
		var err error
		start, err = time.Parse(time.RFC3339, startStr)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid start timestamp, expected RFC3339: " + err.Error()})
			return
		}
		end, err = time.Parse(time.RFC3339, endStr)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid end timestamp, expected RFC3339: " + err.Error()})
			return
		}
		if !start.Before(end) {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "start must be before end"})
			return
		}
	default:
		period := 24 * time.Hour
		switch periodStr {
		case "7d":
			period = 7 * 24 * time.Hour
		case "30d":
			period = 30 * 24 * time.Hour
		case "24h", "":
			period = 24 * time.Hour
		}

		end = time.Now()
		start = end.Add(-period)
	}

	h := ui.historyStore.Query(path, start, end)

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"enabled": true,
		"path":    path,
		"period":  periodStr,
		"start":   start.Format(time.RFC3339),
		"end":     end.Format(time.RFC3339),
		"history": h,
		// Says when the samples do not reach back to start.
		"coverage": ui.historyStore.Coverage(path, start),
		"stats":    ui.historyStore.GetHistoryStats(),
	})
}

// handleAPIHistoryStats reports history.Store statistics independent of any
// single path, so the dashboard's Trends tab can read them without supplying
// a path (which /api/history now requires -- see #96).
func (ui *Server) handleAPIHistoryStats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if ui.historyStore == nil {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"enabled": false,
		})
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"enabled": true,
		"stats":   ui.historyStore.GetHistoryStats(),
	})
}

// handleAPITrends serves history.TrendData. A change is not always measured
// over the time its name says, and these fields say what it was:
//   - changeWindows["24h"|"7d"|"30d"].spanSeconds: time between the baseline
//     sample and the current one. Older samples are thinned, so it can be
//     somewhat longer than the window.
//   - changeWindows[...].complete: false when no sample is as old as the
//     window; the change then covers only spanSeconds.
//
// /api/history reports the same for its requested start as coverage
// (availableFrom, complete).
func (ui *Server) handleAPITrends(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if ui.historyStore == nil {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"enabled": false,
			"trends":  []history.TrendData{},
		})
		return
	}

	path := r.URL.Query().Get("path")

	if path != "" {
		trend := ui.historyStore.GetTrend(path)
		if trend == nil {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"enabled": true,
				"trend":   nil,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"enabled": true,
			"trend":   trend,
		})
		return
	}

	trends := ui.historyStore.GetAllTrends()
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"enabled": true,
		"trends":  trends,
		"count":   len(trends),
	})
}

func (ui *Server) handleAPIPolicies(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if ui.client == nil {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"enabled":  false,
			"policies": []policy.NamespacePolicy{},
		})
		return
	}

	ctx := r.Context()
	policies, err := policy.GetAllNamespacePolicies(ctx, ui.client)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error":    err.Error(),
			"policies": []policy.NamespacePolicy{},
		})
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"enabled":  ui.agent != nil && ui.agent.EnablePolicy(),
		"policies": policies,
		"count":    len(policies),
	})
}

func (ui *Server) handleAPIViolations(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if ui.client == nil {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"violations": []policy.Violation{},
		})
		return
	}

	ctx := r.Context()
	violations, err := policy.GetViolations(ctx, ui.client)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error":      err.Error(),
			"violations": []policy.Violation{},
		})
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"violations": violations,
		"count":      len(violations),
	})
}

// handleAPIQuotaPolicies is the REST facade #13's acceptance criteria ask
// for: it returns exactly what quotapolicy.List reads from the CRD (the
// same dynamic-client List call the agent's own sync cycle makes), never
// a separately maintained copy of quota policy state. There is
// deliberately no write path here -- the CRD (kubectl/GitOps) is the only
// way to create or modify a QuotaPolicy; this endpoint is read-only.
func (ui *Server) handleAPIQuotaPolicies(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if ui.dynamicClient == nil {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"enabled": false,
			"items":   []v1alpha1.QuotaPolicy{},
		})
		return
	}

	ctx := r.Context()
	policies, err := quotapolicy.List(ctx, ui.dynamicClient)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"error": err.Error(),
			"items": []v1alpha1.QuotaPolicy{},
		})
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"enabled": true,
		"items":   policies,
		"count":   len(policies),
	})
}

func (ui *Server) handleAPIFiles(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	path := r.URL.Query().Get("path")
	if path == "" {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "path is required"})
		return
	}

	// Security check: ensure path is under basePath
	cleanPath := filepath.Clean(path)
	cleanBase := filepath.Clean(ui.basePath)

	rel, err := filepath.Rel(cleanBase, cleanPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "access denied"})
		return
	}

	// Symlink escape check
	if evalPath, err := filepath.EvalSymlinks(cleanPath); err == nil {
		if evalBase, err := filepath.EvalSymlinks(cleanBase); err == nil {
			evalPath = filepath.Clean(evalPath)
			evalBase = filepath.Clean(evalBase)
			relEval, err := filepath.Rel(evalBase, evalPath)
			if err != nil || relEval == ".." || strings.HasPrefix(relEval, ".."+string(filepath.Separator)) || filepath.IsAbs(relEval) {
				w.WriteHeader(http.StatusForbidden)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "access denied"})
				return
			}
		}
	}

	entries, err := os.ReadDir(path)
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	var files []FileInfo
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			continue
		}

		size := info.Size()
		if entry.IsDir() {
			size = int64(status.GetDirSize(filepath.Join(path, entry.Name())))
		}

		files = append(files, FileInfo{
			Name:    entry.Name(),
			Size:    size,
			SizeStr: util.FormatBytes(size),
			IsDir:   entry.IsDir(),
		})
	}

	sort.Slice(files, func(i, j int) bool {
		if files[i].IsDir != files[j].IsDir {
			return files[i].IsDir
		}
		return files[i].Name < files[j].Name
	})

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"path":  path,
		"files": files,
		"count": len(files),
	})
}

func (ui *Server) authMiddleware(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if ui.authToken == "" {
			next(w, r)
			return
		}
		// D5: require the "Bearer " scheme; TrimPrefix also accepted a bare
		// token. The 401 declares its body type and the expected scheme.
		token, isBearer := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !isBearer || subtle.ConstantTimeCompare([]byte(token), []byte(ui.authToken)) != 1 {
			ui.logRejected(r)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("WWW-Authenticate", "Bearer")
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}

// logRejected records a rejected request.
// D9: make rejections visible; never log the header or token.
func (ui *Server) logRejected(r *http.Request) {
	ui.rejectMu.Lock()
	defer ui.rejectMu.Unlock()

	now := time.Now
	if ui.now != nil {
		now = ui.now
	}
	at := now()
	if !ui.lastRejectLog.IsZero() && at.Sub(ui.lastRejectLog) < rejectLogInterval {
		ui.rejectSuppressed++
		return
	}
	slog.Warn("Rejected unauthenticated API request", "remote", r.RemoteAddr,
		"method", truncate(r.Method, rejectLogMethodMax), "path", truncate(r.URL.Path, rejectLogPathMax),
		"suppressed", ui.rejectSuppressed)
	ui.lastRejectLog, ui.rejectSuppressed = at, 0
}

// truncate bounds s to max bytes, marking a cut with "...".
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func (ui *Server) handleAPIOrphansScan(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "method not allowed"})
		return
	}

	if ui.agent == nil || ui.client == nil {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"orphans": []OrphanInfo{},
			"count":   0,
		})
		return
	}

	orphans, err := ui.agent.ListOrphans(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"orphans": orphans,
		"count":   len(orphans),
	})
}

// D35: /api/orphans/cleanup reads two booleans, so its body is bounded. It is
// read whole, so that padding after the value counts too; any other read error
// is left to the decoder, as before. Cost: a larger body is refused. Escape
// hatch: none needed, send only the two fields.
const maxCleanupBody = 64 << 10

func (ui *Server) handleAPIOrphansCleanup(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "method not allowed"})
		return
	}

	if ui.agent == nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "agent not available"})
		return
	}

	var req struct {
		DryRun  *bool `json:"dryRun"`
		DryRun2 *bool `json:"dry_run"`
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxCleanupBody))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		refuseBody(w, err, "invalid request body")
		return
	}
	if err := json.NewDecoder(bytes.NewReader(data)).Decode(&req); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid request body"})
		return
	}

	dryRun := true
	if req.DryRun != nil {
		dryRun = *req.DryRun
	} else if req.DryRun2 != nil {
		dryRun = *req.DryRun2
	}

	// A real (non-dry-run) bulk cleanup must pass the same gates as the
	// single-orphan delete above: the request body's dryRun flag is the
	// client's choice, but whether this agent may delete at all is the
	// operator's (--enable-auto-cleanup, --cleanup-dry-run). Without these
	// checks the dashboard's Clean Up button deleted directories on an
	// agent the operator had configured as dry-run or disabled.
	if !dryRun {
		if !ui.agent.EnableAutoCleanup() {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "cleanup is not enabled"})
			return
		}
		if ui.agent.CleanupDryRun() {
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "deletion not allowed in dry-run mode"})
			return
		}
	}

	// Same check and reasoning as handleAPIOrphansDelete's HAActive() gate
	// above: refuse the whole request up front for a real (non-dry-run)
	// cleanup attempt rather than let it loop over every orphan calling
	// RemoveOrphan only to have each one individually refuse and get
	// logged as if it were a real per-orphan failure.
	if !dryRun && !ui.agent.HAActive() {
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "this instance is HA standby; quota mutation refused"})
		return
	}

	ctx := r.Context()
	// A failed scan is not "nothing to clean up".
	orphans, err := ui.agent.ListOrphans(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	scanned := ui.countScannedDirectories()

	// Orphans still inside --orphan-grace-period (CanDelete false) are
	// skipped, exactly as the background cleanupOrphans loop skips them.
	// The grace period exists so a directory whose PV is only briefly
	// missing from the informer's view is not deleted; a bulk button must
	// not bypass it.
	cleaned := 0
	eligible := 0
	skipped := 0
	for _, orphan := range orphans {
		if !orphan.CanDelete {
			skipped++
			continue
		}
		eligible++
		if dryRun {
			continue
		}
		if err := ui.agent.RemoveOrphan(orphan); err != nil {
			slog.Error("Failed to remove orphan in bulk cleanup", "path", orphan.Path, "error", err)
		} else {
			cleaned++
			if logger := ui.agent.AuditLogger(); logger != nil {
				logger.LogCleanup(orphan.Path, orphan.DirName, 0, nil)
			}
		}
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"scanned":  scanned,
		"orphaned": len(orphans),
		"eligible": eligible,
		"skipped":  skipped,
		"cleaned":  cleaned,
	})
}

func (ui *Server) countScannedDirectories() int {
	entries, err := os.ReadDir(ui.basePath)
	if err != nil {
		return 0
	}
	count := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".") || name == "projects" || name == "projid" {
			continue
		}
		count++

		subEntries, err := os.ReadDir(filepath.Join(ui.basePath, name))
		if err != nil {
			continue
		}
		for _, subEntry := range subEntries {
			if subEntry.IsDir() && !strings.HasPrefix(subEntry.Name(), ".") {
				count++
			}
		}
	}
	return count
}
