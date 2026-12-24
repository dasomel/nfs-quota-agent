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

// printable makes an annotation value safe to print in a terminal table.
func printable(s string) string {
	r := []rune(strings.Map(func(c rune) rune {
		if unicode.IsPrint(c) {
			return c
		}
		return '?'
	}, s))
	if len(r) > 60 {
		r = append(r[:57], '.', '.', '.')
	}
	return string(r)
}

// writeDirTable prints the status table. STATUS REASON and ENFORCED appear only
// with PV data (pvs != nil); without it the output is the same as before.
func writeDirTable(out io.Writer, dirUsages []DirUsage, pvs []PVStatus, showAll bool) {
	rows := dirRows(dirUsages, pvs)
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	header := "DIRECTORY\tUSED\tQUOTA\tUSED%\tSTATUS"
	if pvs != nil {
		header += "\tSTATUS REASON\tENFORCED"
	}
	fmt.Fprintln(w, header)

	displayCount := len(rows)
	if !showAll && displayCount > 20 {
		displayCount = 20
	}

	for _, row := range rows[:displayCount] {
		du := row.du
		dirName := filepath.Base(du.Path)
		if du.Path == "" {
			dirName = "(" + printable(row.pv.PVName) + ")"
		}
		if len(dirName) > 40 {
			dirName = dirName[:37] + "..."
		}

		usedStr, quotaStr, pctStr, st := "-", "-", "-", "-"
		if row.dir {
			usedStr = util.FormatBytes(int64(du.Used)) // #nosec G115 -- byte counts below 8 EiB
			st = statusLabel(du)
		}
		if du.Quota > 0 {
			quotaStr = util.FormatBytes(int64(du.Quota)) // #nosec G115 -- byte counts below 8 EiB
			pctStr = fmt.Sprintf("%.1f%%", du.QuotaPct)
		}

		reason, enforced := "-", "-"
		if row.pv != nil {
			// A failed apply outranks usage, as on the dashboard. A missing
			// reason reads as EnforcementFailed (integration contract).
			if row.pv.Failed {
				st, reason = "FAILED", "EnforcementFailed"
				if row.pv.Reason != "" {
					reason = printable(row.pv.Reason)
				}
			}
			if row.pv.EnforcedBytes > 0 {
				enforced = util.FormatBytes(int64(row.pv.EnforcedBytes)) // #nosec G115 -- byte counts below 8 EiB
			}
		}

		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s", dirName, usedStr, quotaStr, pctStr, st)
		if pvs != nil {
			fmt.Fprintf(w, "\t%s\t%s", reason, enforced)
		}
		fmt.Fprintln(w)
	}
	_ = w.Flush()

	if !showAll && len(rows) > 20 {
		fmt.Fprintf(out, "\n... and %d more directories (use --all to show all)\n", len(rows)-20)
	}
}
