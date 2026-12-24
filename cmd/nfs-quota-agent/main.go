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

// Package main is the entry point for the nfs-quota-agent CLI.
// It provides commands to run the agent daemon, display quota status,
// generate usage reports, run the web UI dashboard, and execute administrative
// tasks like orphan cleanup.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/dasomel/nfs-quota-agent/internal/agent"
	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/cleanup"
	"github.com/dasomel/nfs-quota-agent/internal/completion"
	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/history"
	"github.com/dasomel/nfs-quota-agent/internal/metrics"
	"github.com/dasomel/nfs-quota-agent/internal/status"
	"github.com/dasomel/nfs-quota-agent/internal/ui"
)

// version is set via ldflags at build time
var version = "dev"

// D1: the dashboard token comes only from the environment; a flag would expose
// it in `ps` output and in the pod spec.
const uiAuthEnvVar = "NFS_QUOTA_UI_AUTH_TOKEN"

// uiAuthToken returns the trimmed dashboard bearer token, "" when unset.
//
// D6: set but blank (e.g. an empty Secret value) is an error, not "off": the
// operator asked for authentication and would otherwise silently get none.
func uiAuthToken() (string, error) {
	value, set := os.LookupEnv(uiAuthEnvVar)
	token := strings.TrimSpace(value)
	if set && token == "" {
		return "", fmt.Errorf("%s is set but blank; give it a token or unset it to run without authentication", uiAuthEnvVar)
	}
	return token, nil
}

// uiOptions adds the dashboard token to opts. Both UI entry points build their
// options through it.
func uiOptions(opts ui.Options) (ui.Options, error) {
	token, err := uiAuthToken()
	opts.AuthToken = token
	return opts, err
}

func printUsage() {
	fmt.Printf(`nfs-quota-agent %s - NFS Quota Management for Kubernetes

Usage:
  nfs-quota-agent [command] [flags]

Commands:
  run          Run the quota agent (default if no command specified)
  status       Show quota status and disk usage
  top          Show top directories by usage
  report       Generate quota report (JSON/YAML)
  cleanup      Remove orphaned quotas (no matching PV)
  ui           Start web UI dashboard
  audit        Query audit logs
  completion   Generate shell completion script
  version      Print version information

Run 'nfs-quota-agent <command> --help' for more information on a command.

Examples:
  # Run agent in cluster
  nfs-quota-agent run --nfs-base-path=/export --provisioner-name=nfs.csi.k8s.io

  # Show quota status
  nfs-quota-agent status --path=/data

  # Show top 10 directories by usage
  nfs-quota-agent top --path=/data -n 10

  # Generate JSON report
  nfs-quota-agent report --path=/data --format=json

  # List quotas of the agent that no PV uses (dry-run, the default)
  nfs-quota-agent cleanup --path=/export --nfs-server-path=/data

  # Remove them without asking
  nfs-quota-agent cleanup --path=/export --nfs-server-path=/data --dry-run=false --force

  # Start web UI
  nfs-quota-agent ui --path=/data --addr=:8080

  # Query audit logs
  nfs-quota-agent audit --file=/var/log/nfs-quota-agent/audit.log

  # Generate shell completion
  source <(nfs-quota-agent completion bash)
`, version)
}

func main() {
	if len(os.Args) < 2 {
		// No command given — default to running the agent with no flags
		runAgent(nil)
		return
	}

	switch os.Args[1] {
	case "run":
		runAgent(os.Args[2:])
	case "status":
		runStatus(os.Args[2:])
	case "top":
		runTop(os.Args[2:])
	case "report":
		runReport(os.Args[2:])
	case "cleanup":
		runCleanup(os.Args[2:])
	case "ui":
		runUI(os.Args[2:])
	case "audit":
		runAudit(os.Args[2:])
	case "completion":
		completion.RunCompletion(os.Args[2:])
	case "version", "--version", "-v":
		fmt.Printf("nfs-quota-agent version %s\n", version)
	case "help", "--help", "-h":
		printUsage()
	default:
		// If not a known command, assume it's a flag for 'run'
		if os.Args[1][0] == '-' {
			runAgent(os.Args[1:])
		} else {
			fmt.Fprintf(os.Stderr, "Unknown command: %s\n\n", os.Args[1])
			printUsage()
			os.Exit(1)
		}
	}
}

func runAgent(args []string) {
	fs := flag.NewFlagSet("run", flag.ExitOnError)

	var (
		kubeconfig      string
		kubeAPI         kubeAPIOptions
		nfsBasePath     string
		nfsServerPath   string
		provisionerName string
		processAllNFS   bool
		syncInterval    time.Duration
		metricsAddr     string
		enableUI        bool
		uiAddr          string
		enableAudit     bool
		auditLogPath    string
		stateDir        string

		// Auto-cleanup options
		enableAutoCleanup bool
		cleanupInterval   time.Duration
		orphanGracePeriod time.Duration
		cleanupDryRun     bool

		// History options
		enableHistory    bool
		historyPath      string
		historyInterval  time.Duration
		historyRetention time.Duration

		// Policy options
		enablePolicy bool

		// QuotaPolicy (quota.nfs.io/v1alpha1) options
		enableQuotaPolicy       bool
		quotaPolicySingleWriter bool

		// Kubernetes Events options (docs/adr/0002-kubernetes-events-and-retry-metrics.md)
		enableEvents bool

		// HA active/standby options (#11)
		haActiveFile string
	)

	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig file (optional, uses in-cluster config if not set)")
	kubeAPI.addFlags(fs)
	fs.StringVar(&nfsBasePath, "nfs-base-path", "/export", "Local path where NFS is mounted")
	fs.StringVar(&nfsServerPath, "nfs-server-path", "/data", "NFS server's export path")
	fs.StringVar(&provisionerName, "provisioner-name", "cluster.local/nfs-subdir-external-provisioner", "Provisioner name to filter PVs: nfs.csi.k8s.io (csi-driver-nfs) or cluster.local/nfs-subdir-external-provisioner (legacy)")
	fs.BoolVar(&processAllNFS, "process-all-nfs", false, "Process all NFS PVs regardless of provisioner")
	fs.DurationVar(&syncInterval, "sync-interval", 30*time.Second, "Interval between quota syncs")
	fs.StringVar(&metricsAddr, "metrics-addr", ":9090", "Address for Prometheus metrics endpoint")
	fs.BoolVar(&enableUI, "enable-ui", false, "Enable web UI dashboard")
	fs.StringVar(&uiAddr, "ui-addr", ":8080", "Web UI listen address")
	fs.BoolVar(&enableAudit, "enable-audit", false, "Enable audit logging")
	fs.StringVar(&auditLogPath, "audit-log-path", "/var/log/nfs-quota-agent/audit.log", "Audit log file path")
	fs.StringVar(&stateDir, "state-dir", "/var/lib/nfs-quota-agent", "Host-backed directory for crash-recovery backups of /etc/projects and /etc/projid (empty disables the backup)")

	// Auto-cleanup flags
	fs.BoolVar(&enableAutoCleanup, "enable-auto-cleanup", false, "Enable automatic orphan directory cleanup")
	fs.DurationVar(&cleanupInterval, "cleanup-interval", 1*time.Hour, "Interval between cleanup runs")
	fs.DurationVar(&orphanGracePeriod, "orphan-grace-period", 24*time.Hour, "Grace period before deleting orphans")
	fs.BoolVar(&cleanupDryRun, "cleanup-dry-run", true, "Dry-run mode for cleanup (no actual deletion)")

	// History flags
	fs.BoolVar(&enableHistory, "enable-history", false, "Enable usage history collection")
	fs.StringVar(&historyPath, "history-path", "/var/lib/nfs-quota-agent/history.json", "Path to store usage history")
	fs.DurationVar(&historyInterval, "history-interval", 5*time.Minute, "Interval between history snapshots")
	fs.DurationVar(&historyRetention, "history-retention", 30*24*time.Hour, "How long to keep history data")

	// Policy flags. --enable-policy gates the web UI's advisory namespace
	// policy/violations views (internal/policy.GetAllNamespacePolicies,
	// GetViolations) — informational only, not enforcement: actual quota
	// sizing never consults it. A --default-quota / --enforce-max-quota
	// pair existed here previously but had no reader anywhere in the
	// codebase, advisory or enforcement (internal/policy.GetNamespacePolicy
	// never gained the "Global Default" tier its own doc comment
	// described), so they were removed rather than left as flags that
	// parsed, validated, and did nothing. See docs/feature-guide.md for
	// what "policy" now actually means: LimitRange and the nfs.io/*-quota
	// annotations only, surfaced for humans via the UI.
	fs.BoolVar(&enablePolicy, "enable-policy", false, "Enable the web UI's advisory namespace quota policy/violations views")

	// QuotaPolicy (quota.nfs.io/v1alpha1) flags. Defaults to false: this is
	// a new CRD-based enforcement path (docs/quotapolicy-design.md), and a
	// cluster with quotapolicies objects but no RBAC/CRD applied yet must
	// not have its agent start resolving a feature it can't reach — see
	// internal/quotapolicy.List's degrade-to-"no policies" behavior for
	// what happens if this is turned on before the CRD exists.
	fs.BoolVar(&enableQuotaPolicy, "enable-quota-policy", false, "Enable QuotaPolicy (quota.nfs.io/v1alpha1) custom resource-based quota enforcement")
	// quotaPolicySingleWriter gates QuotaPolicy *status* write-back only —
	// enforcement is unaffected. This chart is a DaemonSet that explicitly
	// supports several NFS server nodes running at once; every one of them
	// would otherwise overwrite the same QuotaPolicy's status with its own
	// partial appliedClaims/failingClaims view every sync cycle. See
	// docs/quotapolicy-design.md §11 "Multi-writer status" before setting
	// this to true — do so only when exactly one --enable-quota-policy
	// agent runs in the cluster.
	fs.BoolVar(&quotaPolicySingleWriter, "quota-policy-single-writer", false, "Declare this the only QuotaPolicy-enabled agent in the cluster, enabling status write-back (see docs/quotapolicy-design.md)")

	// Kubernetes Events flag. Defaults to false: emitting events.k8s.io/v1
	// Events starts an EventBroadcaster against the API server and needs
	// the events.k8s.io create/patch ClusterRole rule the chart only
	// renders when events.enabled is true (charts/nfs-quota-agent/templates/
	// clusterrole.yaml) -- turning this on without that grant fails every
	// Event write with a 403, silently (Eventf is fire-and-forget; see
	// docs/adr/0002-kubernetes-events-and-retry-metrics.md's option D
	// "Failure semantics"). See internal/events for the recorder itself.
	fs.BoolVar(&enableEvents, "enable-events", false, "Emit events.k8s.io/v1 Kubernetes Events about per-PV quota outcomes (needs the chart's events.enabled RBAC grant)")

	// HA active/standby flag (#11). Empty (default) disables HA gating
	// entirely, so existing single-node/no-HA deployments are unaffected.
	// This agent does not implement election, fencing, or replication
	// itself -- it only reads whether the given path exists. An external
	// HA tool (a Pacemaker resource agent, a DRBD promote/demote hook, a
	// custom script) creates/removes that file to declare this node
	// active/standby. Point it at a path under --state-dir, which is
	// already a host-backed volume in the chart.
	fs.StringVar(&haActiveFile, "ha-active-file", "", "Path whose existence marks this instance as the active HA owner of quota enforcement; a standby instance (path absent) refuses all quota mutation. Empty disables HA gating (default)")

	fs.Usage = func() {
		fmt.Println("Usage: nfs-quota-agent run [flags]")
		fmt.Println("\nRun the quota enforcement agent")
		fmt.Println("\nFlags:")
		fs.PrintDefaults()
	}

	_ = fs.Parse(args)
	if err := kubeAPI.validate(); err != nil {
		slog.Error("Invalid Kubernetes API limits", "error", err)
		os.Exit(1)
	}

	// D6: fail before anything starts; the UI goroutine below can only log.
	var uiOpts ui.Options
	if enableUI {
		opts, err := uiOptions(ui.Options{Addr: uiAddr, BasePath: nfsBasePath, NfsServerPath: nfsServerPath})
		if err != nil {
			slog.Error("Invalid Web UI configuration", "error", err)
			os.Exit(1)
		}
		uiOpts = opts
	}

	// Create Kubernetes client
	var config *rest.Config
	var err error

	if kubeconfig != "" {
		config, err = clientcmd.BuildConfigFromFlags("", kubeconfig)
	} else {
		config, err = rest.InClusterConfig()
	}
	if err != nil {
		slog.Error("Failed to create Kubernetes config", "error", err)
		os.Exit(1)
	}

	kubeAPI.apply(config)
	slog.Info("Kubernetes API client limits", "kube_api_qps", config.QPS, "kube_api_burst", config.Burst)

	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		slog.Error("Failed to create Kubernetes client", "error", err)
		os.Exit(1)
	}

	// Create and configure agent
	ag := agent.NewQuotaAgent(client, nfsBasePath, nfsServerPath, provisionerName)
	ag.SetProcessAllNFS(processAllNFS)
	ag.SetSyncInterval(syncInterval)
	ag.SetStateDir(stateDir)

	// Configure auto-cleanup
	ag.SetEnableAutoCleanup(enableAutoCleanup)
	ag.SetCleanupIntervalDuration(cleanupInterval)
	ag.SetOrphanGracePeriodDuration(orphanGracePeriod)
	ag.SetCleanupDryRunFlag(cleanupDryRun)

	// Configure history
	var historyStore *history.Store
	if enableHistory {
		historyStore, err = history.NewStore(historyPath, historyInterval, historyRetention)
		if err != nil {
			slog.Error("Failed to create history store", "error", err)
		} else {
			ag.SetHistoryStore(historyStore)
			slog.Info("History collection enabled", "path", historyPath, "interval", historyInterval)
		}
	}

	// Configure policy
	ag.SetEnablePolicy(enablePolicy)

	// Configure QuotaPolicy (quota.nfs.io/v1alpha1). The dynamic client is
	// only constructed when the feature is enabled — it needs the same
	// rest.Config already built above, and building it unconditionally
	// would be one more thing to fail (and log about) for every agent that
	// never turns this on.
	ag.SetQuotaPolicyEnabled(enableQuotaPolicy)
	ag.SetQuotaPolicySingleWriter(quotaPolicySingleWriter)
	ag.SetHAActiveFile(haActiveFile)
	// Declared here (not inside the if block) so the UI server below can
	// also use it for the /api/quota-policies read-only facade (#13) --
	// the same client the agent's own sync cycle lists QuotaPolicy
	// objects with, not a second one.
	var dynamicClient dynamic.Interface
	if enableQuotaPolicy {
		dc, err := dynamic.NewForConfig(config)
		if err != nil {
			slog.Error("Failed to create dynamic Kubernetes client for QuotaPolicy; quota policy enforcement will be skipped", "error", err)
		} else {
			dynamicClient = dc
			ag.SetDynamicClient(dynamicClient)
		}
	}

	// Initialize audit logger if enabled
	if enableAudit {
		auditConfig := audit.Config{
			Enabled:  true,
			FilePath: auditLogPath,
		}
		auditLogger, err := audit.NewLogger(auditConfig)
		if err != nil {
			slog.Error("Failed to create audit logger", "error", err)
			os.Exit(1)
		}
		ag.SetAuditLogger(auditLogger)
		defer func() {
			if err := auditLogger.Close(); err != nil {
				slog.Error("Failed to close audit logger", "error", err)
			}
		}()
		slog.Info("Audit logging enabled", "path", auditLogPath)
	}

	// Configure Kubernetes Events
	// (docs/adr/0002-kubernetes-events-and-retry-metrics.md). window is
	// 2*syncInterval, not syncInterval itself -- see events.NewRecorder's
	// doc comment for why a window equal to the periodic sync's own tick
	// period never actually suppresses anything on that path. Not gated
	// behind an error path the way the dynamic client construction above
	// is: NewRecorder only wraps the client-go clientset the agent already
	// successfully constructed, so there is nothing further here that can
	// fail at startup.
	if enableEvents {
		eventRecorder := events.NewRecorder(client, 2*syncInterval)
		ag.SetEventRecorder(eventRecorder)
		defer eventRecorder.Shutdown()
		slog.Info("Kubernetes Events enabled", "reportingController", events.ReportingController)
	}

	// Handle signals
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()

	startMetrics(ctx, ag, metricsAddr, version)

	// Start UI server if enabled
	if enableUI {
		if enableAudit {
			uiOpts.AuditLogPath = auditLogPath
		}
		uiOpts.Client = client
		uiOpts.Agent = ag
		uiOpts.HistoryStore = historyStore
		uiOpts.DynamicClient = dynamicClient
		go func() {
			slog.Info("Starting Web UI", "addr", uiAddr)
			if err := ui.StartServer(uiOpts); err != nil {
				slog.Error("Web UI server failed", "error", err)
			}
		}()
	}

	if err := ag.Run(ctx); err != nil {
		slog.Error("Agent failed", "error", err)
		os.Exit(1)
	}
}

// startMetrics serves the metrics endpoint at addr and samples usage for it,
// since a scrape only formats the last sample. An empty addr does neither and
// returns nil; otherwise the channel is the sampler's (StartUsageSampler).
func startMetrics(ctx context.Context, ag *agent.QuotaAgent, addr, version string) <-chan struct{} {
	if addr == "" {
		return nil
	}
	sampling := ag.StartUsageSampler(ctx)
	go metrics.StartServer(addr, ag, version)
	return sampling
}

func runStatus(args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)

	var (
		path          string
		showAll       bool
		nfsServerPath string
		kubeconfig    string
	)

	fs.StringVar(&path, "path", "/data", "NFS export path to check")
	fs.BoolVar(&showAll, "all", false, "Show all directories (default: top 20)")
	fs.StringVar(&nfsServerPath, "nfs-server-path", "/data", "NFS server's export path (for matching PVs to directories)")
	fs.StringVar(&kubeconfig, "kubeconfig", "", "Path to kubeconfig file for PV apply status (optional, uses in-cluster config if not set)")

	fs.Usage = func() {
		fmt.Println("Usage: nfs-quota-agent status [flags]")
		fmt.Println("\nShow quota status and disk usage")
		fmt.Println("\nFlags:")
		fs.PrintDefaults()
	}

	_ = fs.Parse(args)

	if err := status.ShowStatus(path, showAll, statusPVs(kubeconfig, nfsServerPath, path)); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func runTop(args []string) {
	fs := flag.NewFlagSet("top", flag.ExitOnError)

	var (
		path  string
		count int
		watch bool
	)

	fs.StringVar(&path, "path", "/data", "NFS export path to check")
	fs.IntVar(&count, "n", 10, "Number of top directories to show")
	fs.BoolVar(&watch, "watch", false, "Watch mode (refresh every 5s)")

	fs.Usage = func() {
		fmt.Println("Usage: nfs-quota-agent top [flags]")
		fmt.Println("\nShow top directories by disk usage")
		fmt.Println("\nFlags:")
		fs.PrintDefaults()
	}

	_ = fs.Parse(args)

	if err := status.ShowTop(path, count, watch); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func runReport(args []string) {
	fs := flag.NewFlagSet("report", flag.ExitOnError)

	var (
		path   string
		format string
		output string
	)

	fs.StringVar(&path, "path", "/data", "NFS export path to check")
	fs.StringVar(&format, "format", "table", "Output format: table, json, yaml, csv")
	fs.StringVar(&output, "output", "", "Output file (default: stdout)")

	fs.Usage = func() {
		fmt.Println("Usage: nfs-quota-agent report [flags]")
		fmt.Println("\nGenerate quota report")
		fmt.Println("\nFlags:")
		fs.PrintDefaults()
	}

	_ = fs.Parse(args)

	if err := status.GenerateReport(path, format, output); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func runUI(args []string) {
	fs := flag.NewFlagSet("ui", flag.ExitOnError)

	var (
		path          string
		addr          string
		auditLogPath  string
		nfsServerPath string
	)

	fs.StringVar(&path, "path", "/data", "NFS export path")
	fs.StringVar(&addr, "addr", ":8080", "Web UI listen address")
	fs.StringVar(&auditLogPath, "audit-log", "/var/log/nfs-quota-agent/audit.log", "Audit log file path")
	fs.StringVar(&nfsServerPath, "nfs-server-path", "/data", "NFS server's export path (for path mapping)")

	fs.Usage = func() {
		fmt.Println("Usage: nfs-quota-agent ui [flags]")
		fmt.Println("\nStart web UI dashboard for monitoring quotas and audit logs")
		fmt.Println("\nFlags:")
		fs.PrintDefaults()
		fmt.Println("\nThe UI will be available at http://localhost:8080 (or your specified address)")
	}

	_ = fs.Parse(args)

	opts, err := uiOptions(ui.Options{
		Addr:          addr,
		BasePath:      path,
		NfsServerPath: nfsServerPath,
		AuditLogPath:  auditLogPath,
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Starting NFS Quota Web UI...\n")
	fmt.Printf("Path: %s\n", path)
	fmt.Printf("Audit: %s\n", auditLogPath)
	fmt.Printf("URL:  http://localhost%s\n\n", addr)

	if err := ui.StartServer(opts); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func runCleanup(args []string) {
	fs := flag.NewFlagSet("cleanup", flag.ExitOnError)

	var opts cleanup.Options

	fs.StringVar(&opts.BasePath, "path", "/data", "Export directory, spelled as in the projects file (the agent's --nfs-base-path)")
	fs.StringVar(&opts.NfsServerPath, "nfs-server-path", "/data", "NFS server's export path (for path mapping)")
	fs.StringVar(&opts.ProvisionerName, "provisioner-name", cleanup.DefaultProvisionerName, "Must equal the agent's --provisioner-name; the chart's default is nfs.csi.k8s.io, this default is the legacy name")
	fs.StringVar(&opts.Kubeconfig, "kubeconfig", "", "Path to kubeconfig file (uses in-cluster config if not set)")
	fs.StringVar(&opts.ProjectsFile, "projects-file", cleanup.DefaultProjectsFile, "Projects file the agent writes")
	fs.StringVar(&opts.ProjidFile, "projid-file", cleanup.DefaultProjidFile, "Projid file the agent writes")
	fs.StringVar(&opts.AuditLogPath, "audit-log", "", "Audit log file to record removals in (empty records nothing)")
	fs.StringVar(&opts.StateDir, "state-dir", "/var/lib/nfs-quota-agent", "Host-backed directory for crash-recovery backups of the projects/projid files (empty disables the backup; useful when run standalone on a host without the agent's state directory)")
	fs.BoolVar(&opts.DryRun, "dry-run", true, "Dry-run mode (no changes)")
	fs.BoolVar(&opts.Force, "force", false, "Remove without asking for confirmation (needs --dry-run=false)")
	fs.BoolVar(&opts.AllowEmptyPVList, "allow-empty-pv-list", false, "The cluster really has no PVs on this export: remove although the PV list is empty or matches nothing under --path")

	fs.Usage = func() {
		fmt.Println("Usage: nfs-quota-agent cleanup [flags]")
		fmt.Println("\nRemove orphaned quotas that have no matching PV in Kubernetes: lift the limit")
		fmt.Println("and remove the /etc/projects and /etc/projid lines. Directories are not deleted.")
		fmt.Println("Only the agent's own projects (pv_ name, derived ID) are touched; XFS and ext4 only.")
		fmt.Println("There is no lock against a running agent: run it when no PV is being created,")
		fmt.Println("resized or deleted, and not on an HA standby.")
		fmt.Println("--path must be exactly the agent's --nfs-base-path (not a parent of it); running")
		fmt.Println("inside the agent pod is recommended. Removal is refused when the PV list is empty")
		fmt.Println("or shows no volume of this export (--allow-empty-pv-list overrides), or when an")
		fmt.Println("applied PV's recorded path contradicts --path/--nfs-server-path. Both mapping")
		fmt.Println("files must exist. A leftover name line goes only if no limit is read back for it.")
		fmt.Println("\nFlags:")
		fs.PrintDefaults()
		fmt.Println("\nExamples (inside the agent pod of a chart install):")
		fmt.Println("  # Dry-run (default, shows what would be removed)")
		fmt.Println("  nfs-quota-agent cleanup --path=/export --provisioner-name=nfs.csi.k8s.io")
		fmt.Println("")
		fmt.Println("  # Remove, after a confirmation prompt, and record it")
		fmt.Println("  nfs-quota-agent cleanup --path=/export --provisioner-name=nfs.csi.k8s.io \\")
		fmt.Println("    --dry-run=false --audit-log=/var/log/nfs-quota-agent/audit.log")
		fmt.Println("")
		fmt.Println("  # Remove without confirmation")
		fmt.Println("  nfs-quota-agent cleanup --path=/export --provisioner-name=nfs.csi.k8s.io --dry-run=false --force")
	}

	_ = fs.Parse(args)

	if _, err := cleanup.RunCleanup(opts); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}
}

func runAudit(args []string) {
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

	fs.StringVar(&filePath, "file", "/var/log/nfs-quota-agent/audit.log", "Audit log file path")
	fs.StringVar(&action, "action", "", "Filter by action (CREATE, UPDATE, DELETE, CLEANUP)")
	fs.StringVar(&pvName, "pv", "", "Filter by PV name")
	fs.StringVar(&namespace, "namespace", "", "Filter by namespace")
	fs.StringVar(&startTime, "start", "", "Start time (RFC3339 format)")
	fs.StringVar(&endTime, "end", "", "End time (RFC3339 format)")
	fs.BoolVar(&failsOnly, "fails-only", false, "Show only failed operations")
	fs.StringVar(&format, "format", "table", "Output format: table, json, text")
	fs.IntVar(&limit, "limit", 100, "Maximum number of entries to show")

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

	_ = fs.Parse(args)

	// Build filter
	filter := audit.Filter{
		Action:    audit.Action(action),
		PVName:    pvName,
		Namespace: namespace,
		OnlyFails: failsOnly,
	}

	if startTime != "" {
		if t, err := time.Parse(time.RFC3339, startTime); err == nil {
			filter.StartTime = t
		} else {
			fmt.Fprintf(os.Stderr, "Invalid start time format: %s\n", startTime)
			os.Exit(1)
		}
	}

	if endTime != "" {
		if t, err := time.Parse(time.RFC3339, endTime); err == nil {
			filter.EndTime = t
		} else {
			fmt.Fprintf(os.Stderr, "Invalid end time format: %s\n", endTime)
			os.Exit(1)
		}
	}

	// Query audit log
	entries, err := audit.QueryLog(filePath, filter)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error reading audit log: %v\n", err)
		os.Exit(1)
	}

	// Apply limit
	if len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}

	if len(entries) == 0 {
		fmt.Println("No audit entries found matching the filter.")
		return
	}

	fmt.Printf("Found %d audit entries:\n\n", len(entries))
	audit.PrintEntries(entries, format)
}
