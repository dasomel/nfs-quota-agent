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

package audit

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// Filter filters audit entries
type Filter struct {
	Action    Action
	PVName    string
	Namespace string
	Path      string
	StartTime time.Time
	EndTime   time.Time
	OnlyFails bool
}

// Matches checks if an entry matches the filter
func (f Filter) Matches(entry Entry) bool {
	if f.Action != "" && entry.Action != f.Action {
		return false
	}
	if f.PVName != "" && entry.PVName != f.PVName {
		return false
	}
	if f.Namespace != "" && entry.Namespace != f.Namespace {
		return false
	}
	if f.Path != "" && entry.Path != f.Path {
		return false
	}
	if !f.StartTime.IsZero() && entry.Timestamp.Before(f.StartTime) {
		return false
	}
	if !f.EndTime.IsZero() && entry.Timestamp.After(f.EndTime) {
		return false
	}
	if f.OnlyFails && entry.Success {
		return false
	}
	return true
}

// QueryLog returns the entries of the audit log that match filter, one entry
// per line as Logger writes them. skipped counts the lines that are not an
// entry, including a last line that is still being written.
func QueryLog(filePath string, filter Filter) (entries []Entry, skipped int, err error) {
	file, err := os.Open(filePath)
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if cerr := file.Close(); cerr != nil {
			slog.Warn("Failed to close audit log file", "path", filePath, "error", cerr)
		}
	}()

	// D5: ReadBytes, not a Scanner: an error message can make a valid entry
	// longer than any fixed buffer. Cost: a huge junk line is held in memory.
	reader := bufio.NewReader(file)
	for {
		line, readErr := reader.ReadBytes('\n')
		if readErr != nil && readErr != io.EOF {
			return nil, 0, readErr
		}

		if line = bytes.TrimSpace(line); len(line) > 0 {
			var entry Entry
			// Only an object: null would decode to an entry of zero values.
			if line[0] != '{' || json.Unmarshal(line, &entry) != nil {
				skipped++
			} else if filter.Matches(entry) {
				entries = append(entries, entry)
			}
		}

		if readErr == io.EOF {
			return entries, skipped, nil
		}
	}
}

// removalNote says why a DELETE or CLEANUP entry removed something: "OK" alone
// reads as if the limit were gone, which for pv_deleted it is not.
func removalNote(e Entry) string {
	if e.Action != ActionDelete && e.Action != ActionCleanup {
		return ""
	}
	note := ""
	if e.Reason != "" {
		note += " reason=" + e.Reason
	}
	if e.ReplacedByPV != "" {
		note += " replaced_by_pv=" + e.ReplacedByPV
	}
	return note
}

// PrintEntries prints audit entries in a formatted table
func PrintEntries(entries []Entry, format string) {
	switch format {
	case "table":
		fmt.Printf("%-20s %-8s %-30s %-40s %-10s %s\n",
			"TIMESTAMP", "ACTION", "PV_NAME", "PATH", "STATUS", "QUOTA")
		fmt.Println(strings.Repeat("-", 120))

		for _, entry := range entries {
			status := "OK"
			if !entry.Success {
				status = "FAIL"
			}
			quota := ""
			if entry.NewQuota > 0 {
				quota = util.FormatBytes(entry.NewQuota)
			}

			pvName := entry.PVName
			if len(pvName) > 30 {
				pvName = pvName[:27] + "..."
			}
			// Quoted: a directory name can hold terminal control characters.
			path := strconv.Quote(entry.Path)
			if len(path) > 40 {
				path = "..." + path[len(path)-37:]
			}

			fmt.Printf("%-20s %-8s %-30s %-40s %-10s %s%s\n",
				entry.Timestamp.Format("2006-01-02 15:04:05"),
				entry.Action,
				pvName,
				path,
				status,
				quota,
				removalNote(entry),
			)
		}
	default:
		for _, entry := range entries {
			fmt.Printf("[%s] %s: %s -> %q (success=%v)%s\n",
				entry.Timestamp.Format(time.RFC3339),
				entry.Action,
				entry.PVName,
				entry.Path,
				entry.Success,
				removalNote(entry),
			)
		}
	}
}
