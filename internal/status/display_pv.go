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

package status

import (
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"unicode"
	"unicode/utf8"

	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// PVStatus is what a PersistentVolume says about the quota on a directory.
type PVStatus struct {
	PVName        string
	Path          string // local directory; "" if it has none under the base path
	Failed        bool
	Reason        string
	EnforcedBytes uint64
}

type dirRow struct {
	du  DirUsage
	dir bool // du describes a directory on disk
	pv  *PVStatus
}

// dirRows joins each directory with the first PV on its path, and adds a row
// for every failed PV that is not that one. Failed rows come first, so the
// 20-row limit cannot hide them.
func dirRows(dirUsages []DirUsage, pvs []PVStatus) []dirRow {
	var rows []dirRow
	shown := make([]bool, len(pvs))
	for _, du := range dirUsages {
		row := dirRow{du: du, dir: true}
		for i := range pvs {
			if pvs[i].Path == du.Path {
				row.pv, shown[i] = &pvs[i], true
				break
			}
		}
		rows = append(rows, row)
	}
	for i := range pvs {
		if pvs[i].Failed && !shown[i] {
			rows = append(rows, dirRow{du: DirUsage{Path: pvs[i].Path}, pv: &pvs[i]})
		}
	}
	failed := func(r dirRow) int {
		if r.pv != nil && r.pv.Failed {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(rows, func(a, b dirRow) int { return failed(a) - failed(b) })
	return rows
}

// Sanitize replaces what a terminal would act on or what would break a line.
func Sanitize(s string) string {
	return strings.Map(func(c rune) rune {
		if unicode.IsPrint(c) {
			return c
		}
		return '?'
	}, s)
}

// truncate cuts s to at most n runes.
func truncate(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n-3]) + "..."
	}
	return s
}

// printable makes a cluster- or filesystem-derived value safe for a table cell.
func printable(s string) string {
	return truncate(Sanitize(s), 60)
}

// D27: with PV data the table stays within 100 columns: the reason shares the
// STATUS column, ENFORCED appears only when some limit differs from the QUOTA
// column, and the directory name gets what is left, between dirMin and dirMax
// runes (dirMin still fits the longest reason next to ENFORCED). Cost: a long
// name is cut further than without PV data, and East Asian wide characters
// take two terminal columns each while counting as one.
const (
	tableWidth = 100
	dirMax     = 40
	dirMin     = 13
	colGap     = 2
)

// writeDirTable prints the status table. Reasons and ENFORCED appear only with
// PV data (pvs != nil); without it the layout is the same as before.
func writeDirTable(out io.Writer, dirUsages []DirUsage, pvs []PVStatus, showAll bool) {
	rows := dirRows(dirUsages, pvs)
	displayCount := len(rows)
	if !showAll && displayCount > 20 {
		displayCount = 20
	}

	// name, used, quota, pct, status, enforced
	cells := [][6]string{{"DIRECTORY", "USED", "QUOTA", "USED%", "STATUS", "ENFORCED"}}
	enforcedShown := false
	for _, row := range rows[:displayCount] {
		du := row.du
		name := printable(filepath.Base(du.Path))
		if du.Path == "" {
			name = "(" + printable(row.pv.PVName) + ")"
		}

		usedStr, quotaStr, pctStr, st := "-", "-", "-", "-"
		if row.dir {
			usedStr = util.FormatBytes(int64(du.Used)) // #nosec G115 -- byte counts below 8 EiB
			st = statusLabel(du)
		}
		if du.LimitUnknown {
			quotaStr, pctStr = "unknown", "unknown"
		} else if du.Quota > 0 {
			quotaStr = util.FormatBytes(int64(du.Quota)) // #nosec G115 -- byte counts below 8 EiB
			pctStr = fmt.Sprintf("%.1f%%", du.QuotaPct)
		}

		enforced := "-"
		if row.pv != nil {
			// A failed apply outranks usage, as on the dashboard. A missing
			// reason reads as EnforcementFailed (integration contract).
			if row.pv.Failed {
				reason := "EnforcementFailed"
				if row.pv.Reason != "" {
					reason = printable(row.pv.Reason)
				}
				st = "FAILED " + reason
			}
			if row.pv.EnforcedBytes > 0 {
				limit := util.FormatBytes(int64(row.pv.EnforcedBytes)) // #nosec G115 -- byte counts below 8 EiB
				if limit != quotaStr {
					enforced, enforcedShown = limit, true
				}
			}
		}
		cells = append(cells, [6]string{name, usedStr, quotaStr, pctStr, st, enforced})
	}

	columns := 5
	if enforcedShown {
		columns = 6
	}
	nameWidth := dirMax
	if pvs != nil {
		rest := 0
		for col := 1; col < columns; col++ {
			width := 0
			for _, c := range cells {
				width = max(width, utf8.RuneCountInString(c[col]))
			}
			rest += colGap + width
		}
		nameWidth = min(dirMax, max(dirMin, tableWidth-rest))
	}

	w := tabwriter.NewWriter(out, 0, 0, colGap, ' ', 0)
	for _, c := range cells {
		c[0] = truncate(c[0], nameWidth)
		fmt.Fprintln(w, strings.Join(c[:columns], "\t"))
	}
	_ = w.Flush()

	if !showAll && len(rows) > 20 {
		fmt.Fprintf(out, "\n... and %d more directories (use --all to show all)\n", len(rows)-20)
	}
}
