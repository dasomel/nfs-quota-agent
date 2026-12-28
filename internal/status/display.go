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
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// ShowStatus displays the current quota status
// pvs is nil when no PersistentVolume data is available.
func ShowStatus(basePath string, showAll bool, pvs []PVStatus) error {
	// Detect filesystem type
	fsType, err := quota.DetectFSType(basePath)
	if err != nil {
		return fmt.Errorf("failed to detect filesystem: %w", err)
	}

	// Get overall disk usage
	diskUsage, err := GetDiskUsage(basePath)
	if err != nil {
		return fmt.Errorf("failed to get disk usage: %w", err)
	}

	// Print header
	fmt.Printf("NFS Quota Status\n")
	fmt.Printf("================\n\n")
	fmt.Printf("Path:       %s\n", basePath)
	fmt.Printf("Filesystem: %s\n", fsType)
	fmt.Printf("Total:      %s\n", util.FormatBytes(int64(diskUsage.Total)))
	fmt.Printf("Used:       %s (%.1f%%)\n", util.FormatBytes(int64(diskUsage.Used)), diskUsage.UsedPct)
	fmt.Printf("Available:  %s\n\n", util.FormatBytes(int64(diskUsage.Available)))

	// Get directory quotas. Literal /etc/projects, /etc/projid: this is the
	// standalone `status` CLI path, with no agent instance to read a
	// configured --projects-file/--projid-file from.
	dirUsages, unknown, err := ReadDirUsages(basePath, fsType, "/etc/projects", "/etc/projid")
	if err != nil {
		return fmt.Errorf("failed to get directory usages: %w", err)
	}
	// The exit code stays 0: the table says what it could not read.
	warnLimits(os.Stdout, unknown)

	failed := 0
	for _, pv := range pvs {
		if pv.Failed {
			failed++
		}
	}

	if len(dirUsages) == 0 && failed == 0 {
		if unknown != nil {
			fmt.Println("No directories found.")
		} else {
			fmt.Println("No project quotas configured.")
		}
		return nil
	}

	// Sort by used space (descending)
	sort.Slice(dirUsages, func(i, j int) bool {
		return dirUsages[i].Used > dirUsages[j].Used
	})

	// Print directory table
	fmt.Printf("Directory Quotas (%d total)\n", len(dirUsages))
	fmt.Println(strings.Repeat("-", 80))
	writeDirTable(os.Stdout, dirUsages, pvs, showAll)

	// Summary
	var totalUsed, totalQuota uint64
	warningCount, exceededCount := 0, 0
	for _, du := range dirUsages {
		totalUsed += du.Used
		totalQuota = addSaturating(totalQuota, du.Quota)
		if du.Quota > 0 {
			if du.QuotaPct >= 100 {
				exceededCount++
			} else if du.QuotaPct >= 90 {
				warningCount++
			}
		}
	}

	fmt.Printf("\nSummary:\n")
	fmt.Printf("  Total directories: %d\n", len(dirUsages))
	fmt.Printf("  Total used:        %s\n", util.FormatBytes(int64(totalUsed)))
	if unknown != nil {
		fmt.Printf("  Total quota:       unknown\n")
		fmt.Printf("  Warnings:          unknown\n")
		fmt.Printf("  Exceeded:          unknown\n")
	} else {
		fmt.Printf("  Total quota:       %s\n", formatTotal(totalQuota))
	}
	if unknown == nil && (warningCount > 0 || exceededCount > 0) {
		fmt.Printf("  Warnings:          %d (90%% or more used)\n", warningCount)
		fmt.Printf("  Exceeded:          %d (100%% or more used)\n", exceededCount)
	}
	if failed > 0 {
		fmt.Printf("  Failed volumes:    %d\n", failed)
	}

	return nil
}

// warnLimits says that the limits below are not known.
func warnLimits(out io.Writer, unknown *LimitsError) {
	if unknown == nil {
		return
	}
	fmt.Fprintf(out, "Warning: %s\n%s\n\n", Sanitize(unknown.Error()), unknownNote(unknown.Partial))
}

// unknownNote says what a table with unread limits means.
func unknownNote(partial bool) string {
	if partial {
		return "Limits shown as unknown are not absent; their used sizes are apparent file sizes."
	}
	return "Limits are unknown, not absent; used sizes are apparent file sizes."
}

// addSaturating stops at the largest value instead of wrapping around: two
// huge limits must not add up to a small total.
func addSaturating(a, b uint64) uint64 {
	if b > math.MaxUint64-a {
		return math.MaxUint64
	}
	return a + b
}

// formatTotal is util.FormatBytes for a total, which takes an int64.
func formatTotal(v uint64) string {
	return util.FormatBytes(int64(min(v, math.MaxInt64)))
}

// statusLabel returns the STATUS column value ShowStatus prints for du.
// The 100% check must come before the 90% check: every value that is
// >= 100 is also >= 90, so the reverse order can never print EXCEEDED.
func statusLabel(du DirUsage) string {
	switch {
	case du.LimitUnknown:
		return "unknown"
	case du.Quota == 0:
		return "no quota"
	case du.QuotaPct >= 100:
		return "EXCEEDED"
	case du.QuotaPct >= 90:
		return "WARNING"
	default:
		return "OK"
	}
}

// ShowTop displays top directories by usage
func ShowTop(basePath string, count int, watch bool) error {
	showOnce := func() error {
		fsType, err := quota.DetectFSType(basePath)
		if err != nil {
			return err
		}

		diskUsage, err := GetDiskUsage(basePath)
		if err != nil {
			return err
		}

		dirUsages, unknown, err := ReadDirUsages(basePath, fsType, "/etc/projects", "/etc/projid")
		if err != nil {
			return err
		}

		// Sort by used space (descending)
		sort.Slice(dirUsages, func(i, j int) bool {
			return dirUsages[i].Used > dirUsages[j].Used
		})

		// Clear screen in watch mode
		if watch {
			fmt.Print("\033[H\033[2J")
		}

		// Print header
		fmt.Printf("NFS Quota Top - %s\n", time.Now().Format("15:04:05"))
		fmt.Printf("Path: %s | Total: %s | Used: %s (%.1f%%) | Free: %s\n\n",
			basePath,
			util.FormatBytes(int64(diskUsage.Total)),
			util.FormatBytes(int64(diskUsage.Used)),
			diskUsage.UsedPct,
			util.FormatBytes(int64(diskUsage.Available)),
		)

		warnLimits(os.Stdout, unknown)

		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "#\tDIRECTORY\tUSED\tQUOTA\tUSED%\tBAR")

		displayCount := count
		if displayCount > len(dirUsages) {
			displayCount = len(dirUsages)
		}

		for i := 0; i < displayCount; i++ {
			du := dirUsages[i]
			dirName := truncate(Sanitize(filepath.Base(du.Path)), 35)

			usedStr := util.FormatBytes(int64(du.Used))
			quotaStr := "-"
			pctStr := "-"
			bar := ""

			if du.LimitUnknown {
				quotaStr, pctStr = "unknown", "unknown"
			} else if du.Quota > 0 {
				quotaStr = util.FormatBytes(int64(du.Quota))
				pctStr = fmt.Sprintf("%.1f%%", du.QuotaPct)
				bar = MakeProgressBar(du.QuotaPct, 20)
			}

			fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\n",
				i+1, dirName, usedStr, quotaStr, pctStr, bar)
		}
		w.Flush()

		if watch {
			fmt.Println("\nPress Ctrl+C to exit")
		}

		return nil
	}

	if watch {
		for {
			if err := showOnce(); err != nil {
				return err
			}
			time.Sleep(5 * time.Second)
		}
	}

	return showOnce()
}

// MakeProgressBar creates a text progress bar
func MakeProgressBar(pct float64, width int) string {
	if pct > 100 {
		pct = 100
	}
	filled := int(pct / 100 * float64(width))
	if filled > width {
		filled = width
	}

	bar := strings.Repeat("█", filled) + strings.Repeat("░", width-filled)

	if pct >= 90 {
		return fmt.Sprintf("[%s]!", bar)
	}
	return fmt.Sprintf("[%s]", bar)
}
