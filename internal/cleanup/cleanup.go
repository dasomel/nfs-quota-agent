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

// Package cleanup provides functions to identify and remove orphaned filesystem quotas
// that no longer have a corresponding Kubernetes PersistentVolume. It supports dry-run options,
// interactive confirmations, and CLI execution. It lifts limits and removes mapping
// lines; it never deletes directories.
package cleanup

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/dasomel/nfs-quota-agent/internal/audit"
	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/status"
	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// OrphanedQuota represents a quota without corresponding PV
type OrphanedQuota struct {
	ProjectID   string
	ProjectName string
	Path        string // "" for a half-removed project: a name line only
	DirExists   bool
	DirSize     uint64
	// LimitBytes is the hard limit read from the filesystem, 0 if unreadable.
	LimitBytes uint64
}

// SkippedQuota represents a project that was deliberately left alone
// instead of being classified orphaned, along with why.
type SkippedQuota struct {
	ProjectID   string
	ProjectName string
	Path        string
	Reason      string
}

// Result contains the cleanup operation results
type Result struct {
	ScannedCount          int
	ActiveCount           int
	OrphanedCount         int
	SkippedAmbiguousCount int
	CleanedCount          int
	FailedCount           int
	Orphans               []OrphanedQuota
	Skipped               []SkippedQuota
}

// activeSets holds, for a snapshot of PVs, the local paths we can confidently
// say are active and the local paths whose mapping is too ambiguous to trust
// either way (fallback-derived NFS path mapping, or two distinct PVs
// resolving to the same local path). Ambiguous paths are never treated as
// safe to delete, even though they are also not confirmed active.
type activeSets struct {
	active    map[string]bool
	ambiguous map[string]bool
	names     map[string]bool // project names PVs map to
	live      *livePaths
	pvs       []v1.PersistentVolume
}

// buildActiveSets lists the current PVs and classifies each into confidently
// active or ambiguous local paths using pvpath, the single source of truth
// also used by internal/agent and internal/ui.
func buildActiveSets(ctx context.Context, client kubernetes.Interface, basePath string, opts Options) (*activeSets, error) {
	nfsServerPath := opts.NfsServerPath
	pvs, err := listPVs(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("failed to list PVs: %w", err)
	}

	sets := &activeSets{
		active:    make(map[string]bool),
		ambiguous: make(map[string]bool),
		names:     make(map[string]bool),
		live:      findLivePaths(pvs, nfsServerPath, basePath, opts.ProvisionerName),
		pvs:       pvs,
	}
	owner := make(map[string]string) // local path -> PV name that confidently claimed it

	for i := range pvs {
		pv := &pvs[i]
		sets.names[projectName(pv)] = true
		nfsPath := pvpath.NFSPath(pv)
		if nfsPath == "" {
			continue
		}

		local := pvpath.ToLocal(nfsPath, nfsServerPath, basePath)
		localPath := filepath.Clean(local.Path)

		if local.Fallback {
			// Fallback-derived mapping: nfsPath didn't match nfsServerPath,
			// so localPath is only a basename guess. Multiple distinct NFS
			// paths could collide on it, so we can't trust it to prove
			// either liveness or orphan status for that path.
			sets.ambiguous[localPath] = true
			continue
		}

		if prevOwner, seen := owner[localPath]; seen && prevOwner != pv.Name {
			// Two distinct active PVs map to the same local path — a
			// configuration inconsistency we should not paper over by
			// guessing which one is "real".
			sets.ambiguous[localPath] = true
			delete(sets.active, localPath)
			continue
		}

		owner[localPath] = pv.Name
		sets.active[localPath] = true
	}

	// An ambiguous path can never simultaneously be treated as confidently
	// active, even if some other PV happened to map to it cleanly.
	for p := range sets.ambiguous {
		delete(sets.active, p)
	}

	return sets, nil
}

const pvPageSize = 500

// listPVs returns every PV: a page taken for the whole list would leave the
// volumes on later pages looking deleted.
func listPVs(ctx context.Context, client kubernetes.Interface) ([]v1.PersistentVolume, error) {
	var pvs []v1.PersistentVolume
	opts := metav1.ListOptions{Limit: pvPageSize}
	for {
		page, err := client.CoreV1().PersistentVolumes().List(ctx, opts)
		if err != nil {
			return nil, err
		}
		pvs = append(pvs, page.Items...)
		if page.Continue == "" {
			return pvs, nil
		}
		opts.Continue = page.Continue
	}
}

// classifyResult is what scanning one project entry from /etc/projects
// decided.
type classifyResult int

const (
	classifyActive classifyResult = iota
	classifyAmbiguous
	classifyOutsideRoot
	classifyOrphaned
)

// classifyProject decides what to do with one project path given the
// current active/ambiguous sets and the cleanup root. It never classifies a
// path as orphaned unless it is confidently outside both the active and
// ambiguous sets and confidently inside basePath.
func classifyProject(sets *activeSets, basePath, projectPath string) (classifyResult, string) {
	cleanPath := filepath.Clean(projectPath)

	if sets.active[cleanPath] {
		return classifyActive, ""
	}
	if sets.ambiguous[cleanPath] {
		return classifyAmbiguous, "path matches an ambiguous NFS-to-local mapping (fallback-derived or claimed by multiple PVs); refusing to guess"
	}
	if !pvpath.Contains(basePath, cleanPath) {
		return classifyOutsideRoot, fmt.Sprintf("path resolves outside the cleanup root %s; refusing to act on it", basePath)
	}
	return classifyOrphaned, ""
}

// Options configures RunCleanup. Empty ProjectsFile, ProjidFile and
// ProvisionerName take the agent's defaults.
type Options struct {
	BasePath        string
	NfsServerPath   string
	ProvisionerName string
	// The values above that were given rather than defaulted. The others are
	// replaced by what the agent recorded under StateDir (D15).
	PathGiven            bool
	NfsServerPathGiven   bool
	ProvisionerNameGiven bool
	Kubeconfig           string
	// StateDir holds the mapping-file lock (quota D3), the crash-recovery backup
	// and the agent's settings (quota D5); it must be the agent's. "" disables
	// all of them.
	StateDir     string
	ProjectsFile string
	ProjidFile   string
	AuditLogPath string // "" records nothing
	DryRun       bool
	Force        bool // skip the confirmation prompt
	// AllowEmptyPVList removes although the PV list shows no volume of this
	// export (see refusal).
	AllowEmptyPVList bool

	// recorded is set when the agent's record was there and agreed with the
	// values.
	recorded bool
}

const pvListTimeout = 30 * time.Second

// listActiveSets gets its own deadline each time: the confirmation prompt may
// outlast any deadline started before it.
func listActiveSets(client kubernetes.Interface, basePath string, opts Options) (*activeSets, error) {
	ctx, cancel := context.WithTimeout(context.Background(), pvListTimeout)
	defer cancel()
	return buildActiveSets(ctx, client, basePath, opts)
}

// warnOldMappingFiles reports mapping files under the base path, which this
// command read before (and the first agent release wrote).
//
// D4: the flags win and the old files are never read implicitly. Reason: the
// agent does not maintain them, and they sit inside the exported tree. Cost: a
// host still relying on them must pass the flags. Escape hatch:
// --projects-file and --projid-file.
func warnOldMappingFiles(basePath string, opts Options) {
	for _, f := range []struct{ old, used string }{
		{filepath.Join(basePath, "projects"), opts.ProjectsFile},
		{filepath.Join(basePath, "projid"), opts.ProjidFile},
	} {
		old, err := os.ReadFile(f.old)
		if err != nil {
			continue
		}
		if used, err := os.ReadFile(f.used); err != nil || !bytes.Equal(old, used) {
			fmt.Printf("WARNING: %s exists and differs from %s; only %s is read.\n", f.old, f.used, f.used)
		}
	}
}

// readLimits is best effort: it only labels what is listed.
func readLimits(basePath, fsType string, opts Options) map[string]uint64 {
	var report quota.LimitReport
	var err error
	switch fsType {
	case quota.FSTypeXFS:
		report, err = quota.GetXFSLimits(basePath, opts.ProjectsFile, opts.ProjidFile)
	case quota.FSTypeExt4:
		report, err = quota.GetExt4Limits(basePath, opts.ProjectsFile, opts.ProjidFile)
	}
	if err != nil {
		fmt.Printf("WARNING: cannot read current limits: %v\n", err)
	}
	return report.ByPath
}

// D10: both mapping files must exist, for a dry run too. Reason: a mistyped
// path would read as an empty file, and every name line in the other one as a
// leftover. The agent's readers keep treating a missing file as empty. Cost: a
// host where the agent has not written a mapping yet gets an error instead of
// "nothing found". Escape hatch: create the empty file.
func readMappings(opts Options) (projects, projids map[string]string, err error) {
	for _, f := range []struct{ flag, path string }{
		{"--projects-file", opts.ProjectsFile},
		{"--projid-file", opts.ProjidFile},
	} {
		if _, err := os.Stat(f.path); err != nil {
			return nil, nil, fmt.Errorf("mapping file unavailable, check %s: %w", f.flag, err)
		}
	}
	if projects, err = quota.ReadProjectsFile(opts.ProjectsFile); err != nil {
		return nil, nil, fmt.Errorf("failed to read projects file: %w", err)
	}
	if projids, err = quota.ReadProjidFile(opts.ProjidFile); err != nil {
		return nil, nil, fmt.Errorf("failed to read projid file: %w", err)
	}
	return projects, projids, nil
}

// removeOrphan re-checks one listed orphan against the PVs and files as they
// are now, then lifts its limit and removes its lines. skipped is why it was
// left alone; err means the removal failed.
//
// D5: limit first, lines only after the limit reads back as lifted. Reason:
// the lines are the only record of which ID still holds a limit, so a failure
// can be retried. Cost: if removing the projects line fails, an unlimited
// project stays listed until the next run repeats both steps; if only the
// projid line fails, the next run lists that name line (halfRemoved, D9). Escape
// hatch: edit the file by hand; the content before the last finished rewrite is
// <name>.prev under --state-dir. An unfinished one (<name>.pending) is restored
// by the next write or start, over any hand edit (quota D4).
func removeOrphan(client kubernetes.Interface, basePath, fsType string, o OrphanedQuota, opts Options) (skipped string, err error) {
	sets, err := listActiveSets(client, basePath, opts)
	if err != nil {
		return "", fmt.Errorf("final pre-delete validation: %w", err)
	}
	projects, projids, err := readMappings(opts)
	if err != nil {
		return "", err
	}
	if err := recheckAgentSettings(opts); err != nil {
		return "", fmt.Errorf("final pre-delete validation: %w", err)
	}
	if err := refusal(sets, basePath, projects, projids, opts); err != nil {
		return "", fmt.Errorf("final pre-delete validation: %w", err)
	}
	var claim quota.ProjectClaim
	if o.Path == "" {
		if reason := unlocatable(sets); reason != "" {
			return reason, nil
		}
		left, err := halfRemoved(sets, opts)
		if err != nil {
			return "", err
		}
		if !slices.Contains(left, OrphanedQuota{ProjectID: o.ProjectID, ProjectName: o.ProjectName}) {
			return "mapping changed since it was listed", nil
		}
		if err := confirmNoLimit(basePath, fsType, o); err != nil {
			return fmt.Sprintf("limit not confirmed as absent, name line kept: %v", err), nil
		}
		claim = quota.ProjectClaim{IDs: []string{o.ProjectID}, Names: []string{o.ProjectName}}
	} else {
		if projects[o.ProjectID] != o.Path || projids[o.ProjectID] != o.ProjectName {
			return "mapping changed since it was listed", nil
		}
		if decision, reason := classifyProject(sets, basePath, o.Path); decision != classifyOrphaned {
			if reason == "" {
				reason = "path became active since the initial scan"
			}
			return reason, nil
		}
		if claim, err = agentClaim(sets, basePath, o.ProjectID, o.ProjectName, o.Path, opts); err != nil {
			return err.Error(), nil
		}
		if err := quota.RemoveQuotaByID(basePath, fsType, o.ProjectID); err != nil {
			return "", err
		}
		if err := confirmLifted(basePath, fsType, o); err != nil {
			return "", fmt.Errorf("limit not confirmed as lifted, mapping lines kept: %w", err)
		}
	}
	if err := quota.RetireProjects(claim, opts.ProjectsFile, opts.ProjidFile, opts.StateDir); err != nil {
		return "", fmt.Errorf("no limit in force, but mapping lines remain: %w", err)
	}
	if err := verifyRetired(claim, opts); err != nil {
		return "", fmt.Errorf("no limit in force, but mapping lines remain: %w", err)
	}
	return "", nil
}

func printRefused(why error) {
	fmt.Printf("REFUSED: a real run would be refused and remove nothing: %v\n\n", why)
}

// RunCleanup lists the agent's project mappings that no PV uses and, unless
// opts.DryRun, lifts their limits and removes their mapping lines. It deletes
// no directory. A failed removal is returned as an error with the Result.
//
// Mapping-file writes are locked against a running agent (quota D3), the
// decision that a project is unused and the lifting of its limit are not: the
// agent must not be applying or removing quotas meanwhile.
func RunCleanup(opts Options) (*Result, error) {
	if opts.ProjectsFile == "" {
		opts.ProjectsFile = DefaultProjectsFile
	}
	if opts.ProjidFile == "" {
		opts.ProjidFile = DefaultProjidFile
	}
	fromAgent, settingsRefused := useAgentSettings(&opts)
	if opts.ProvisionerName == "" {
		opts.ProvisionerName = DefaultProvisionerName
	}
	basePath := filepath.Clean(opts.BasePath)
	source := func(flag string) string {
		if fromAgent[flag] {
			return " (from the agent's settings)"
		}
		return ""
	}

	fmt.Printf("NFS Quota Cleanup\n")
	fmt.Printf("=================\n\n")
	pathSource := source("--path")
	if !opts.PathGiven && pathSource == "" {
		pathSource = " (the default, not from the agent)"
	}
	fmt.Printf("Path: %s%s\n", basePath, pathSource)
	fmt.Printf("NFS server path: %s%s\n", opts.NfsServerPath, source("--nfs-server-path"))
	if fromAgent["--provisioner-name"] {
		fmt.Printf("Provisioner name: %s%s\n", opts.ProvisionerName, source("--provisioner-name"))
	}
	fmt.Printf("Mode: %s\n\n", map[bool]string{true: "DRY-RUN (no changes)", false: "LIVE"}[opts.DryRun])

	fsType, fsErr := quota.DetectFSType(basePath)
	if fsErr == nil && fsType == quota.FSTypeBtrfs {
		fmt.Println("Btrfs uses qgroup quotas and does not use projects/projid files. Auto-cleanup is not supported for Btrfs currently.")
		return &Result{}, nil
	}

	fmt.Printf("Mapping files: %s, %s\n", opts.ProjectsFile, opts.ProjidFile)
	warnOldMappingFiles(basePath, opts)

	var config *rest.Config
	var err error
	if opts.Kubeconfig != "" {
		config, err = clientcmd.BuildConfigFromFlags("", opts.Kubeconfig)
	} else {
		config, err = rest.InClusterConfig()
	}
	if err != nil {
		return nil, fmt.Errorf("failed to create Kubernetes config: %w", err)
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("failed to create Kubernetes client: %w", err)
	}

	sets, err := listActiveSets(client, basePath, opts)
	if err != nil {
		// Fail-closed: if we can't confirm what's active, we make no
		// removal decisions at all.
		return nil, err
	}

	fmt.Printf("Found %d confidently active NFS PersistentVolume path(s), %d ambiguous\n\n", len(sets.active), len(sets.ambiguous))

	projects, projids, err := readMappings(opts)
	if err != nil {
		return nil, err
	}

	result := Result{ScannedCount: len(projects)}
	skip := func(id, name, path, reason string) {
		result.Skipped = append(result.Skipped, SkippedQuota{ProjectID: id, ProjectName: name, Path: path, Reason: reason})
		result.SkippedAmbiguousCount = len(result.Skipped)
	}
	ids := make([]string, 0, len(projects))
	for id := range projects {
		ids = append(ids, id)
	}
	slices.Sort(ids)

	for _, id := range ids {
		path, name := projects[id], projids[id]
		decision, reason := classifyProject(sets, basePath, path)
		if decision == classifyActive {
			result.ActiveCount++
			continue
		}
		if decision == classifyOrphaned {
			if _, err := agentClaim(sets, basePath, id, name, path, opts); err != nil {
				reason = err.Error()
			}
		}
		if reason != "" {
			skip(id, name, path, reason)
			continue
		}
		o := OrphanedQuota{ProjectID: id, ProjectName: name, Path: path}
		if info, err := os.Stat(path); err == nil && info.IsDir() {
			o.DirExists, o.DirSize = true, status.GetDirSize(path)
		}
		result.Orphans = append(result.Orphans, o)
	}
	left, err := halfRemoved(sets, opts)
	if err != nil {
		return nil, err
	}
	if reason := unlocatable(sets); reason != "" {
		for _, o := range left {
			skip(o.ProjectID, o.ProjectName, "", reason)
		}
	} else {
		result.Orphans = append(result.Orphans, left...)
	}
	result.OrphanedCount = len(result.Orphans)

	if len(result.Skipped) > 0 {
		fmt.Printf("Skipped %d project(s) instead of guessing:\n\n", len(result.Skipped))
		for _, s := range result.Skipped {
			fmt.Printf("  [SKIP] %s (%s) %s — %s\n", s.ProjectID, s.ProjectName, s.Path, s.Reason)
		}
		fmt.Println()
	}

	if len(result.Orphans) == 0 {
		fmt.Println("No orphaned quotas found.")
		if settingsRefused == nil {
			return &result, nil
		}
		// Wrong settings can also hide every orphan.
		printRefused(settingsRefused)
		if opts.DryRun {
			return &result, nil
		}
		return &result, fmt.Errorf("refusing to remove: %w", settingsRefused)
	}

	limits := readLimits(basePath, fsType, opts)
	fmt.Printf("Found %d orphaned quotas:\n\n", len(result.Orphans))
	fmt.Printf("%-12s %-35s %-12s %s\n", "PROJECT_ID", "PROJECT_NAME", "LIMIT", "PATH")
	fmt.Printf("%s\n", strings.Repeat("-", 90))
	for i := range result.Orphans {
		o := &result.Orphans[i]
		limit := "unknown"
		if o.LimitBytes = limits[o.Path]; o.LimitBytes > 0 {
			limit = util.FormatBytes(int64(o.LimitBytes))
		}
		path, st := o.Path, "dir missing"
		if path == "" {
			path, st = "(no projects line)", "leftover name line"
		} else if o.DirExists {
			st = fmt.Sprintf("dir exists (%s)", util.FormatBytes(int64(o.DirSize)))
		}
		fmt.Printf("%-12s %-35s %-12s %s  [%s]\n", o.ProjectID, o.ProjectName, limit, path, st)
	}
	fmt.Println()

	refused := settingsRefused
	if refused == nil {
		refused = refusal(sets, basePath, projects, projids, opts)
	}
	if refused != nil {
		printRefused(refused)
	}

	if opts.DryRun {
		fmt.Println("Dry-run mode: No changes made.")
		fmt.Println("Run with --dry-run=false to remove orphaned quotas. Directories are not deleted.")
		return &result, nil
	}
	if refused != nil {
		return &result, fmt.Errorf("refusing to remove: %w", refused)
	}

	if !opts.Force {
		fmt.Print("Remove orphaned quotas? [y/N]: ")
		reader := bufio.NewReader(os.Stdin)
		answer, _ := reader.ReadString('\n')
		answer = strings.TrimSpace(strings.ToLower(answer))
		if answer != "y" && answer != "yes" {
			fmt.Println("Cleanup cancelled.")
			return &result, nil
		}
	}

	fsType, err = quota.DetectFSType(basePath)
	if err != nil {
		return nil, fmt.Errorf("failed to detect filesystem: %w", err)
	}

	// Opened before anything is removed: a configured log that cannot be
	// written stops the run.
	var auditLogger *audit.Logger
	if opts.AuditLogPath != "" {
		auditLogger, err = audit.NewLogger(audit.Config{Enabled: true, FilePath: opts.AuditLogPath})
		if err != nil {
			return nil, fmt.Errorf("failed to create audit logger: %w", err)
		}
		defer func() { _ = auditLogger.Close() }()
	}

	fmt.Println("\nCleaning up orphaned quotas...")
	for _, o := range result.Orphans {
		skipped, err := removeOrphan(client, basePath, fsType, o, opts)
		if skipped != "" {
			fmt.Printf("  [SKIP] %s (%s) %s — %s\n", o.ProjectID, o.ProjectName, o.Path, skipped)
			skip(o.ProjectID, o.ProjectName, o.Path, skipped)
			continue
		}
		if auditLogger != nil {
			n, _ := strconv.ParseUint(o.ProjectID, 10, 32) // validated by agentClaim
			reason := audit.ReasonCleanupCommand
			if o.Path == "" {
				reason = audit.ReasonCleanupLeftover
			}
			auditLogger.LogQuotaDelete("", o.Path, o.ProjectName, uint32(n), err,
				audit.Removal{Reason: reason, FSType: fsType, OldQuota: int64(o.LimitBytes)})
		}
		if err != nil {
			fmt.Printf("  [ERROR] Failed to remove quota for %s: %v\n", o.ProjectID, err)
			result.FailedCount++
			continue
		}
		what := "quota"
		if o.Path == "" {
			what = "leftover name line"
		}
		fmt.Printf("  [OK] Removed %s for project %s (%s) — confirmed still orphaned at delete time\n", what, o.ProjectID, o.ProjectName)
		result.CleanedCount++
	}

	fmt.Printf("\nCleanup complete: %d/%d orphaned quotas removed (%d skipped at delete time, %d failed)\n",
		result.CleanedCount, result.OrphanedCount, result.OrphanedCount-result.CleanedCount-result.FailedCount, result.FailedCount)

	if result.FailedCount > 0 {
		return &result, fmt.Errorf("%d of %d removals failed", result.FailedCount, result.OrphanedCount)
	}
	return &result, nil
}
