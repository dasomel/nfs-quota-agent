package main

import (
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// outputFormatUsage is shared by status and top.
const outputFormatUsage = "Output format: table, json"

func runStatus(args []string) { statusCmd(parseArgs(args)) }

func statusCmd(parse parseFunc) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)

	var (
		path          string
		showAll       bool
		nfsServerPath string
		kubeconfig    string
		format        string
	)

	fs.StringVar(&path, "path", "/data", "NFS export path to check")
	fs.BoolVar(&showAll, "all", false, "Show all directories in the table (default: top 20; JSON always has all)")
	fs.StringVar(&nfsServerPath, "nfs-server-path", "/data", "NFS server's export path (for matching PVs to directories)")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig file for PV apply status (optional, uses in-cluster config if not set)")
	enumVar(fs, &format, "format", "table", outputFormatUsage, "table", "json")

	fs.Usage = func() {
		fmt.Println("Usage: nfs-quota-agent status [flags]")
		fmt.Println("\nShow quota status and disk usage")
		fmt.Println("\nFlags:")
		fs.PrintDefaults()
	}

	if !parse(fs) {
		return
	}

	pvs := statusPVData(kubeconfig, nfsServerPath, path)
	var err error
	if format == "json" {
		err = status.ShowStatusJSON(path, pvs)
	} else {
		err = status.ShowStatus(path, showAll, pvs.PVs)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func runTop(args []string) { topCmd(parseArgs(args)) }

func topCmd(parse parseFunc) {
	fs := flag.NewFlagSet("top", flag.ExitOnError)

	var (
		path   string
		count  int
		watch  bool
		format string
	)

	fs.StringVar(&path, "path", "/data", "NFS export path to check")
	countVar(fs, &count, "n", 10, "Number of top directories to show")
	fs.BoolVar(&watch, "watch", false, "Watch mode (refresh every 5s)")
	enumVar(fs, &format, "format", "table", outputFormatUsage, "table", "json")

	fs.Usage = func() {
		fmt.Println("Usage: nfs-quota-agent top [flags]")
		fmt.Println("\nShow top directories by disk usage")
		fmt.Println("\nFlags:")
		fs.PrintDefaults()
		fmt.Println("\nWith --format=json each snapshot is one line; --watch writes one line per refresh.")
	}

	if !parse(fs) {
		return
	}

	show := status.ShowTop
	if format == "json" {
		show = status.ShowTopJSON
	}
	if err := show(path, count, watch); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func runAudit(args []string) { auditCmd(parseArgs(args)) }

func auditCmd(parse parseFunc) {
	fs := flag.NewFlagSet("audit", flag.ExitOnError)

	var (
		filePath  string
		action    string
		pvName    string
		namespace string
		startTime string
		endTime   string
		failsOnly bool
		format    string
		limit     int
	)

	actions := make([]string, len(audit.Actions))
	for i, a := range audit.Actions {
		actions[i] = string(a)
	}

	fs.StringVar(&filePath, "file", "/var/log/nfs-quota-agent/audit.log", "Audit log file path")
	// D3: ui and cleanup call this file --audit-log; accept that name here too.
	fs.StringVar(&filePath, "audit-log", "/var/log/nfs-quota-agent/audit.log", "Same as --file")
	enumVar(fs, &action, "action", "", "Filter by action: "+strings.Join(actions, ", "), actions...).empty = true
	fs.StringVar(&pvName, "pv", "", "Filter by PV name")
	fs.StringVar(&namespace, "namespace", "", "Filter by namespace")
	fs.StringVar(&startTime, "start", "", "Start time (RFC3339 format)")
	fs.StringVar(&endTime, "end", "", "End time (RFC3339 format)")
	fs.BoolVar(&failsOnly, "fails-only", false, "Show only failed operations")
	enumVar(fs, &format, "format", "table", "Output format: table, json, text", "table", "json", "text").empty = true
	countVar(fs, &limit, "limit", 100, "Maximum number of entries to show")

	fs.Usage = func() {
		fmt.Println("Usage: nfs-quota-agent audit [flags]")
		fmt.Println("\nQuery and display audit logs")
		fmt.Println("\nFlags:")
		fs.PrintDefaults()
		fmt.Println("\nExamples:")
		fmt.Println("  # Show recent audit entries")
		fmt.Println("  nfs-quota-agent audit --file=/var/log/nfs-quota-agent/audit.log")
		fmt.Println("")
		fmt.Println("  # Show only failed operations")
		fmt.Println("  nfs-quota-agent audit --fails-only")
		fmt.Println("")
		fmt.Println("  # Filter by action type")
		fmt.Println("  nfs-quota-agent audit --action=CREATE")
		fmt.Println("")
		fmt.Println("  # Output as JSON")
		fmt.Println("  nfs-quota-agent audit --format=json")
	}

	if !parse(fs) {
		return
	}

	// Build filter
	filter := audit.Filter{
		Action:    audit.Action(action),
		PVName:    pvName,
		Namespace: namespace,
		OnlyFails: failsOnly,
	}

	for _, t := range []struct {
		name, value string
		into        *time.Time
	}{{"start", startTime, &filter.StartTime}, {"end", endTime, &filter.EndTime}} {
		if t.value == "" {
			continue
		}
		parsed, err := time.Parse(time.RFC3339, t.value)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Invalid %s time format: %s (--%s takes RFC3339, for example 2026-01-02T15:04:05Z)\n",
				t.name, t.value, t.name)
			os.Exit(1)
		}
		*t.into = parsed
	}

	// Query audit log
	entries, skipped, err := audit.QueryLog(filePath, filter)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error reading audit log: %v\n", err)
		os.Exit(1)
	}
	if skipped > 0 {
		fmt.Fprintf(os.Stderr, "Warning: skipped %d unreadable line(s) in %s\n", skipped, filePath)
	}

	// Apply limit
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}

	if format == "json" {
		if err := audit.WriteJSON(os.Stdout, entries); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if len(entries) == 0 {
		fmt.Println("No audit entries found matching the filter.")
		return
	}

	fmt.Printf("Found %d audit entries:\n\n", len(entries))
	audit.PrintEntries(entries, format)
}
