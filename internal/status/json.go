package status

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"time"
	"unicode/utf8"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// The JSON documents of `status --format=json` and `top --format=json`. Names
// follow the dashboard's /api/status and /api/quotas where the meaning is the
// same; internal/ui tests that they do not drift. Sizes are bytes. Every field
// is always present; null means there is no such value. The exceptions are
// quotaReportAvailable and limitKnown, written only as false, when the limits
// could not be read; the totals, counts and unread limits are then null too.
// status likewise writes pvKnown, only as false, when PersistentVolumes could
// not be listed; failedCount is then null.

// PVData is what the status command learned from the cluster.
type PVData struct {
	PVs       []PVStatus
	Available bool // the PersistentVolumes were listed
	Unread    bool // there is a cluster, but listing them failed
	Warnings  []string
}

// DiskJSON is the filesystem that holds the export.
type DiskJSON struct {
	Total     uint64  `json:"total"`
	Used      uint64  `json:"used"`
	Available uint64  `json:"available"`
	UsedPct   float64 `json:"usedPct"`
}

// DirJSON is one directory. UsedPct is the share of its quota in use.
type DirJSON struct {
	Directory *string  `json:"directory"`
	Path      *string  `json:"path"`
	Used      *uint64  `json:"used"`
	Quota     *uint64  `json:"quota"`
	UsedPct   *float64 `json:"usedPct"`
	Status    *string  `json:"status"` // ok, warning, exceeded, no_quota, unknown
	// LimitKnown is false when the limit could not be read; Used is then the
	// apparent file size.
	LimitKnown *bool `json:"limitKnown,omitempty"`
}

// StatusDirJSON is a DirJSON joined with its PersistentVolume. QuotaStatus is
// "failed" or null: status reads no other apply state.
type StatusDirJSON struct {
	DirJSON
	PVName             *string `json:"pvName"`
	QuotaStatus        *string `json:"quotaStatus"`
	QuotaStatusReason  *string `json:"quotaStatusReason"`
	EnforcedLimitBytes *uint64 `json:"enforcedLimitBytes"`
	PVKnown            *bool   `json:"pvKnown,omitempty"`
}

// SummaryJSON counts the directories on disk, and the failed volumes.
type SummaryJSON struct {
	TotalDirectories int     `json:"totalDirectories"`
	TotalUsed        uint64  `json:"totalUsed"`
	TotalQuota       *uint64 `json:"totalQuota"`
	WarningCount     *int    `json:"warningCount"`
	ExceededCount    *int    `json:"exceededCount"`
	FailedCount      *int    `json:"failedCount"`
}

// HeaderJSON starts both documents.
type HeaderJSON struct {
	Timestamp  time.Time `json:"timestamp"`
	Path       string    `json:"path"`
	Filesystem string    `json:"filesystem"`
	Disk       DiskJSON  `json:"disk"`
}

// StatusDocument is the output of `status --format=json`.
type StatusDocument struct {
	HeaderJSON
	PVStatusAvailable bool            `json:"pvStatusAvailable"`
	ReportAvailable   *bool           `json:"quotaReportAvailable,omitempty"`
	Summary           SummaryJSON     `json:"summary"`
	Quotas            []StatusDirJSON `json:"quotas"`
	Warnings          []string        `json:"warnings"`
}

// TopDocument is one line of `top --format=json`.
type TopDocument struct {
	HeaderJSON
	ReportAvailable *bool     `json:"quotaReportAvailable,omitempty"`
	Quotas          []DirJSON `json:"quotas"`
	Warnings        []string  `json:"warnings"`
}

// snapshot is what both commands read from the filesystem.
type snapshot struct {
	header   HeaderJSON
	usages   []DirUsage // sorted by used space, largest first
	warnings []string
	unknown  *LimitsError // why there are no limits, nil when there are
}

// reportAvailable is nil, so left out, unless the limits could not be read.
func (s snapshot) reportAvailable() *bool {
	if s.unknown == nil {
		return nil
	}
	return new(bool)
}

func takeSnapshot(basePath string) (snapshot, error) {
	fsType, err := quota.DetectFSType(basePath)
	if err != nil {
		return snapshot{}, fmt.Errorf("failed to detect filesystem: %w", err)
	}
	disk, err := GetDiskUsage(basePath)
	if err != nil {
		return snapshot{}, fmt.Errorf("failed to get disk usage: %w", err)
	}
	// The same literal mapping files as the table commands.
	usages, unknown, err := ReadDirUsages(basePath, fsType, "/etc/projects", "/etc/projid")
	if err != nil {
		return snapshot{}, fmt.Errorf("failed to get directory usages: %w", err)
	}
	sort.Slice(usages, func(i, j int) bool { return usages[i].Used > usages[j].Used })

	s := snapshot{
		header: HeaderJSON{Timestamp: time.Now(), Path: basePath, Filesystem: fsType,
			Disk: DiskJSON{Total: disk.Total, Used: disk.Used, Available: disk.Available, UsedPct: disk.UsedPct}},
		usages:  usages,
		unknown: unknown,
	}
	// The exit code stays 0, as in table mode, which shows no limits then.
	if unknown != nil {
		msg := unknown.Error()
		fmt.Fprintf(os.Stderr, "Warning: %s\n", Sanitize(msg))
		s.warnings = append(s.warnings, msg)
	}
	return s, nil
}

func dirJSON(du DirUsage) DirJSON {
	name, path, used := filepath.Base(du.Path), du.Path, du.Used
	st := "no_quota"
	out := DirJSON{Directory: &name, Path: &path, Used: &used, Status: &st}
	if du.LimitUnknown {
		st, out.LimitKnown = "unknown", new(bool)
	} else if du.Quota > 0 {
		limit, pct := du.Quota, du.QuotaPct
		out.Quota, out.UsedPct = &limit, &pct
		switch {
		case pct >= 100:
			st = "exceeded"
		case pct >= 90:
			st = "warning"
		default:
			st = "ok"
		}
	}
	return out
}

func newStatusDocument(s snapshot, pvs PVData) StatusDocument {
	doc := StatusDocument{
		HeaderJSON:        s.header,
		PVStatusAvailable: pvs.Available,
		ReportAvailable:   s.reportAvailable(),
		Quotas:            []StatusDirJSON{},
		Warnings:          append(append([]string{}, pvs.Warnings...), s.warnings...),
	}
	doc.Summary.TotalDirectories = len(s.usages)
	var totalQuota uint64
	var warnings, exceeded int
	for _, du := range s.usages {
		doc.Summary.TotalUsed += du.Used
		totalQuota = addSaturating(totalQuota, du.Quota)
		if du.Quota > 0 && du.QuotaPct >= 100 {
			exceeded++
		} else if du.Quota > 0 && du.QuotaPct >= 90 {
			warnings++
		}
	}
	if s.unknown == nil {
		doc.Summary.TotalQuota, doc.Summary.WarningCount, doc.Summary.ExceededCount = &totalQuota, &warnings, &exceeded
	}
	if !pvs.Unread {
		failed := 0
		for _, pv := range pvs.PVs {
			if pv.Failed {
				failed++
			}
		}
		doc.Summary.FailedCount = &failed
	}

	// The table's rows and order, without its 20-row limit.
	for _, row := range dirRows(s.usages, pvs.PVs) {
		var entry StatusDirJSON
		if pvs.Unread {
			entry.PVKnown = new(bool)
		}
		if row.dir {
			entry.DirJSON = dirJSON(row.du)
		} else if row.du.Path != "" {
			name, path := filepath.Base(row.du.Path), row.du.Path
			entry.Directory, entry.Path = &name, &path
		}
		if pv := row.pv; pv != nil {
			entry.PVName = &pv.PVName
			if pv.Failed {
				failed, reason := "failed", pv.Reason
				if reason == "" {
					reason = "EnforcementFailed"
				}
				entry.QuotaStatus, entry.QuotaStatusReason = &failed, &reason
			}
			if pv.EnforcedBytes > 0 {
				entry.EnforcedLimitBytes = &pv.EnforcedBytes
			}
		}
		doc.Quotas = append(doc.Quotas, entry)
	}
	return doc
}

func newTopDocument(s snapshot, count int) TopDocument {
	doc := TopDocument{HeaderJSON: s.header, ReportAvailable: s.reportAvailable(), Quotas: []DirJSON{}, Warnings: append([]string{}, s.warnings...)}
	for _, du := range s.usages[:min(count, len(s.usages))] {
		doc.Quotas = append(doc.Quotas, dirJSON(du))
	}
	return doc
}

// writeJSON is json.Encoder, except that C1 controls (U+0080-U+009F) are
// escaped too: a terminal can act on them, as on ESC.
func writeJSON(w io.Writer, doc any, indent string) error {
	var encoded bytes.Buffer
	enc := json.NewEncoder(&encoded)
	enc.SetIndent("", indent)
	if err := enc.Encode(doc); err != nil {
		return err
	}
	// The encoding is valid UTF-8 and has these only inside strings.
	var out []byte
	for _, r := range encoded.String() {
		if r >= 0x80 && r <= 0x9f {
			out = fmt.Appendf(out, `\u%04x`, r)
		} else {
			out = utf8.AppendRune(out, r)
		}
	}
	_, err := w.Write(out)
	return err
}

// ShowStatusJSON is ShowStatus as one JSON document on stdout.
func ShowStatusJSON(basePath string, pvs PVData) error {
	s, err := takeSnapshot(basePath)
	if err != nil {
		return err
	}
	return writeJSON(os.Stdout, newStatusDocument(s, pvs), "  ")
}

// topInterval is the refresh period of `top --watch`; a variable for tests.
var topInterval = 5 * time.Second

// ShowTopJSON is ShowTop as JSON Lines: one document, or with watch one per
// refresh, never with terminal control sequences.
func ShowTopJSON(basePath string, count int, watch bool) error {
	for {
		s, err := takeSnapshot(basePath)
		if err != nil {
			return err
		}
		if err := writeJSON(os.Stdout, newTopDocument(s, count), ""); err != nil {
			return err
		}
		if !watch {
			return nil
		}
		time.Sleep(topInterval)
	}
}

// WriteJSON writes doc indented, escaped as the status documents are.
func WriteJSON(w io.Writer, doc any) error { return writeJSON(w, doc, "  ") }
