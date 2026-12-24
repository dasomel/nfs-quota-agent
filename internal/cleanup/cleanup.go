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
	"errors"
	"fmt"
	"io/fs"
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

// refusal is why nothing may be removed on this PV list, nil if it may.
//
// D6: the list must show that it belongs to this export: at least one listed
// PV either has a project name found in projid, or has an NFS path under
// --nfs-server-path (never the basename fallback) that maps below, not to,
// --path and is there either as a directory or as a path in the projects file.
// Reason: an empty list, or another or rebuilt cluster's, makes every project
// look unused. Cost: after the last NFS PV of this export is deleted the run is
// refused until the operator confirms; a foreign PV that happens to share a
// directory or volume name passes. Escape hatch: --allow-empty-pv-list.
func refusal(sets *activeSets, basePath string, projects, projids map[string]string, opts Options) error {
	if opts.AllowEmptyPVList {
		return nil
	}
	if len(sets.pvs) == 0 {
		return errors.New("the cluster lists no PersistentVolumes; check --kubeconfig, or pass --allow-empty-pv-list if it really has none")
	}
	paths := make(map[string]bool, len(projects))
	for _, p := range projects {
		paths[filepath.Clean(p)] = true
	}
	names := make(map[string]bool, len(projids))
	for _, name := range projids {
		names[name] = true
	}
	base := filepath.Clean(basePath)
	for i := range sets.pvs {
		pv := &sets.pvs[i]
		if names[projectName(pv)] {
			return nil
		}
		nfsPath := pvpath.NFSPath(pv)
		if nfsPath == "" {
			continue
		}
		local := pvpath.ToLocal(nfsPath, opts.NfsServerPath, base)
		if local.Fallback || local.Path == base || !pvpath.Contains(base, local.Path) {
			continue
		}
		if info, err := os.Stat(local.Path); paths[local.Path] || err == nil && info.IsDir() {
			return nil
		}
	}
	return fmt.Errorf("none of the %d listed PersistentVolumes matches a directory under %s or a mapping line, so this does not look like the cluster of this export; check --kubeconfig, --path and --nfs-server-path, or pass --allow-empty-pv-list if it has no volume here", len(sets.pvs), base)
}

// halfRemoved lists the agent's name lines whose ID has no projects line: what
// is left when removing the projid line failed. A name a PV derives is one the
// agent may be adding right now (projid is written first), and an ID with a
// second name is not provably the agent's.
func halfRemoved(sets *activeSets, projects map[string]string, opts Options) ([]OrphanedQuota, error) {
	data, err := os.ReadFile(filepath.Clean(opts.ProjidFile))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read projid file: %w", err)
	}
	ids, names := map[string]int{}, map[string]int{}
	quota.ForEachMappingLine(data, func(name, id string) bool {
		names[name]++
		ids[id]++
		return true
	})
	var found []OrphanedQuota
	quota.ForEachMappingLine(data, func(name, id string) bool {
		_, mapped := projects[id]
		if !mapped && ids[id] == 1 && names[name] == 1 && agentDerived(name, id) && !sets.names[name] {
			found = append(found, OrphanedQuota{ProjectID: id, ProjectName: name})
		}
		return true
	})
	return found, nil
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
	Kubeconfig      string
	// StateDir is where quota.RemoveLineFromFile keeps its crash-recovery
	// backup; "" disables it.
	StateDir     string
	ProjectsFile string
	ProjidFile   string
	AuditLogPath string // "" records nothing
	DryRun       bool
	Force        bool // skip the confirmation prompt
	// AllowEmptyPVList removes although the PV list shows no volume of this
	// export (see refusal).
	AllowEmptyPVList bool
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

func readMappings(opts Options) (projects, projids map[string]string, err error) {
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
// projid line fails, the next run lists that name line (halfRemoved). Escape
// hatch: edit the file by hand; a .bak copy is under --state-dir.
func removeOrphan(client kubernetes.Interface, basePath, fsType string, o OrphanedQuota, opts Options) (skipped string, err error) {
	sets, err := listActiveSets(client, basePath, opts)
	if err != nil {
		return "", fmt.Errorf("final pre-delete validation: %w", err)
	}
	projects, projids, err := readMappings(opts)
	if err != nil {
		return "", err
	}
	if err := refusal(sets, basePath, projects, projids, opts); err != nil {
		return "", fmt.Errorf("final pre-delete validation: %w", err)
	}
	var claim quota.ProjectClaim
	if o.Path == "" {
		left, err := halfRemoved(sets, projects, opts)
		if err != nil {
			return "", err
		}
		if !slices.Contains(left, OrphanedQuota{ProjectID: o.ProjectID, ProjectName: o.ProjectName}) {
			return "mapping changed since it was listed", nil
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
	}
	if err := quota.RemoveQuotaByID(basePath, fsType, o.ProjectID); err != nil {
		return "", err
	}
	if err := confirmLifted(basePath, fsType, o, opts); err != nil {
		return "", fmt.Errorf("limit not confirmed as lifted, mapping lines kept: %w", err)
	}
	if err := quota.RetireProjects(claim, opts.ProjectsFile, opts.ProjidFile, opts.StateDir); err != nil {
		return "", fmt.Errorf("limit lifted, but mapping lines remain: %w", err)
	}
	return "", nil
}

// confirmLifted reads the hard limit back and fails unless there is none.
//
// D7: xfs_quota exits 0 on errors too, so on XFS a missing row counts only
// while the project quota state is also readable and enforced; repquota and
// setquota report failure by exit status. Reason: a tool exiting 0 is not the
// limit being gone. Cost: with enforcement off, XFS lines are kept; a
// half-removed ext4 project has no path to read back and relies on setquota's
// status; a non-default --projid-file naming projects differently from
// /etc/projid hides an ext4 row. Escape hatch: the manual procedure in the
// README.
func confirmLifted(basePath, fsType string, o OrphanedQuota, opts Options) error {
	var limit uint64
	switch fsType {
	case quota.FSTypeXFS:
		n, err := strconv.ParseUint(o.ProjectID, 10, 32)
		if err != nil {
			return err
		}
		got, found, err := quota.GetXFSProjectHardLimit(basePath, uint32(n))
		if err != nil {
			return fmt.Errorf("read back: %w", err)
		}
		if !found {
			return quota.CheckEnforcement(fsType, basePath)
		}
		limit = got
	case quota.FSTypeExt4:
		report, err := quota.GetExt4Limits(basePath, opts.ProjectsFile, opts.ProjidFile)
		if err != nil {
			return fmt.Errorf("read back: %w", err)
		}
		limit = report.ByPath[o.Path]
	default:
		return fmt.Errorf("cannot read back limits on %s", fsType)
	}
	if limit != 0 {
		return fmt.Errorf("a limit of %s is still reported", util.FormatBytes(int64(limit)))
	}
	return nil
}

// RunCleanup lists the agent's project mappings that no PV uses and, unless
// opts.DryRun, lifts their limits and removes their mapping lines. It deletes
// no directory. A failed removal is returned as an error with the Result.
//
// No lock exists between this and a running agent: it must not be applying or
// removing quotas meanwhile.
func RunCleanup(opts Options) (*Result, error) {
	if opts.ProjectsFile == "" {
		opts.ProjectsFile = DefaultProjectsFile
	}
	if opts.ProjidFile == "" {
		opts.ProjidFile = DefaultProjidFile
	}
	if opts.ProvisionerName == "" {
		opts.ProvisionerName = DefaultProvisionerName
	}
	basePath := filepath.Clean(opts.BasePath)

	fmt.Printf("NFS Quota Cleanup\n")
	fmt.Printf("=================\n\n")
	fmt.Printf("Path: %s\n", basePath)
	fmt.Printf("NFS server path: %s\n", opts.NfsServerPath)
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
	left, err := halfRemoved(sets, projects, opts)
	if err != nil {
		return nil, err
	}
	result.Orphans = append(result.Orphans, left...)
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
		return &result, nil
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

	refused := refusal(sets, basePath, projects, projids, opts)
	if refused != nil {
		fmt.Printf("REFUSED: a real run would be refused and remove nothing: %v\n\n", refused)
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
			auditLogger.LogQuotaDelete("", o.Path, o.ProjectName, uint32(n), err,
				audit.Removal{Reason: audit.ReasonCleanupCommand, FSType: fsType, OldQuota: int64(o.LimitBytes)})
		}
		if err != nil {
			fmt.Printf("  [ERROR] Failed to remove quota for %s: %v\n", o.ProjectID, err)
			result.FailedCount++
			continue
		}
		fmt.Printf("  [OK] Removed quota for project %s (%s) — confirmed still orphaned at delete time\n", o.ProjectID, o.ProjectName)
		result.CleanedCount++
	}

	fmt.Printf("\nCleanup complete: %d/%d orphaned quotas removed (%d skipped at delete time, %d failed)\n",
		result.CleanedCount, result.OrphanedCount, result.OrphanedCount-result.CleanedCount-result.FailedCount, result.FailedCount)

	if result.FailedCount > 0 {
		return &result, fmt.Errorf("%d of %d removals failed", result.FailedCount, result.OrphanedCount)
	}
	return &result, nil
}
