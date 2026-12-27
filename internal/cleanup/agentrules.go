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

package cleanup

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	v1 "k8s.io/api/core/v1"

	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// D1: this file repeats rules that live unexported in internal/agent
// (getProjectName, hashProjectName, maxProjectIDProbe, livePaths,
// checkNoSymlink) plus the agent's mapping file defaults. Reason: the command
// must not retire anything the agent would not. Cost: two copies;
// agentrules_test.go drives the agent itself and fails when they drift. Escape
// hatch: export them from one package and delete this copy.
const (
	// DefaultProjectsFile and DefaultProjidFile are the files the agent writes.
	DefaultProjectsFile = "/etc/projects"
	DefaultProjidFile   = "/etc/projid"
	// DefaultProvisionerName matches the run command's --provisioner-name.
	DefaultProvisionerName = "cluster.local/nfs-subdir-external-provisioner"

	csiNFSDriver          = "nfs.csi.k8s.io"
	projectNameAnnotation = "nfs.io/project-name"
	quotaStatusAnnotation = "nfs.io/quota-status"
	quotaStatusApplied    = "applied"
	derivedProjectPrefix  = "pv_"
	maxProjectIDProbe     = 4096
)

func projectName(pv *v1.PersistentVolume) string {
	if name := pv.Annotations[projectNameAnnotation]; name != "" {
		return name
	}
	name := strings.ReplaceAll(pv.Name, "-", "_")
	if len(name) > 32 {
		name = name[:32]
	}
	return derivedProjectPrefix + name
}

func hashProjectName(name string) uint32 {
	var hash uint32 = 2166136261
	for _, c := range name {
		hash ^= uint32(c) //nolint:gosec // G115: ranging a string never yields a negative rune
		hash *= 16777619
	}
	return (hash % 4294967293) + 1
}

// livePaths is every local path a PV's data could be at, by the agent's orphan
// rule: every suffix of every mountable server path may be the part under the
// base path.
type livePaths struct {
	paths     map[string]bool
	ancestors map[string]bool
	// relative is every PV's path below the export.
	relative map[string]bool
	// unknown is set when some PV's data cannot be located, which leaves no
	// path provably unused.
	unknown error
}

func findLivePaths(pvs []v1.PersistentVolume, nfsServerPath, basePath, provisioner string) *livePaths {
	base := filepath.Clean(basePath)
	live := &livePaths{paths: map[string]bool{}, ancestors: map[string]bool{}, relative: map[string]bool{}}
	for i := range pvs {
		pv := &pvs[i]
		nfsPaths, noShare := pvpath.MountPaths(pv)
		// D8: the agent's orphan rule (the configured provisioner), plus
		// csi-driver-nfs whatever the flag says. Reason: that driver is the
		// chart's default while the flag's default is the legacy name, and its
		// volumes without share can only be NFS ones. Other drivers do not
		// block. Cost: stricter than the agent for an nfs.csi.k8s.io volume.
		// Escape hatch: the manual procedure in the README.
		if noShare && (pv.Spec.CSI.Driver == provisioner || pv.Spec.CSI.Driver == csiNFSDriver) {
			live.unknown = fmt.Errorf("PV %s: CSI volume has no share", pv.Name)
		}
		for _, nfsPath := range nfsPaths {
			nfsPath = filepath.Clean("/" + nfsPath)
			if nfsPath == "/" || pvpath.Contains(nfsPath, nfsServerPath) || pvpath.Contains(nfsPath, base) {
				live.add(pv.Name, base, base)
			}
			local := pvpath.ToLocal(nfsPath, nfsServerPath, base)
			if rel, err := filepath.Rel(base, local.Path); err == nil && rel != "." {
				live.relative[rel] = true
			}
			parts := strings.Split(strings.Trim(nfsPath, "/"), "/")
			for j := range parts {
				if suffix := filepath.Join(parts[j:]...); suffix != "" {
					live.add(pv.Name, base, filepath.Join(base, suffix))
				}
			}
		}
	}
	return live
}

func (l *livePaths) add(pvName, base, path string) {
	if l.paths[path] {
		return
	}
	l.paths[path] = true
	for dir := path; !l.ancestors[dir]; dir = filepath.Dir(dir) {
		l.ancestors[dir] = true
	}
	if err := checkNoSymlink(base, path); err != nil {
		l.unknown = fmt.Errorf("PV %s: %w", pvName, err)
	}
}

// protects reports whether path is a live path, contains one, or lies inside
// one.
func (l *livePaths) protects(path string) bool {
	if l.ancestors[path] {
		return true
	}
	for {
		if l.paths[path] {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
}

// looksLikeAPVs reports whether path ends, on whole segments, with some PV's
// path below the export.
//
// D13: such a path is kept wherever it lies. Reason: with --path a parent of
// the agent's base path, the data of a PV is at base/<export>/<relative>, which
// protects does not cover, and a stale project there, or a live volume recorded
// under an older name, would be lifted. A server path outside
// --nfs-server-path counts by its last segment, as pvpath.ToLocal maps it.
// Cost: a real orphan whose path ends like a PV's (the same directory name) is
// kept. Escape hatch: the manual procedure in the README, or a corrected
// --path, which helps only if the orphan's path does not end that way.
func (l *livePaths) looksLikeAPVs(path string) bool {
	for i, c := range path {
		if c == filepath.Separator && l.relative[path[i+1:]] {
			return true
		}
	}
	return false
}

func checkNoSymlink(base, path string) error {
	if path == base || !pvpath.Contains(base, path) {
		return nil
	}
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return err
	}
	current := base
	for _, name := range strings.Split(rel, string(filepath.Separator)) {
		current = filepath.Join(current, name)
		info, err := os.Lstat(current)
		switch {
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR):
			return nil
		case err != nil:
			return err
		case info.Mode()&fs.ModeSymlink != 0:
			return fmt.Errorf("%s is a symlink", current)
		}
	}
	return nil
}

// agentDerived reports whether id is one the agent derives for its name.
func agentDerived(name, id string) bool {
	n, err := strconv.ParseUint(id, 10, 32)
	return err == nil && strings.HasPrefix(name, derivedProjectPrefix) && uint32(n)-hashProjectName(name) < maxProjectIDProbe
}

// agentClaim returns the mapping lines of an unused project, or why it is left
// alone. path and name are what the files record for id.
//
// D2: everything must hold -- a pv_ name, an ID the agent derives for it, one
// name, one ID and one path inside the base path, and no PV that may use the
// path or name. Reason: the files are shared with administrators and lifting a
// limit is not undone by the next sync. Cost: custom nfs.io/project-name
// projects and anything inconsistent stay until removed by hand. Escape hatch:
// the manual procedure in the README.
func agentClaim(sets *activeSets, basePath, id, name, path string, opts Options) (quota.ProjectClaim, error) {
	base, clean := filepath.Clean(basePath), filepath.Clean(path)
	switch {
	case !strings.HasPrefix(name, derivedProjectPrefix):
		return quota.ProjectClaim{}, fmt.Errorf("project name %q was not derived by the agent (no %q prefix)", name, derivedProjectPrefix)
	case clean == base:
		return quota.ProjectClaim{}, errors.New("path is the base path itself")
	case slices.Contains(strings.Split(path, "/"), ".."):
		return quota.ProjectClaim{}, errors.New(`path contains ".."`)
	}
	if !agentDerived(name, id) {
		return quota.ProjectClaim{}, fmt.Errorf("project id %s is not one the agent derives for %q", id, name)
	}
	if sets.live.unknown != nil {
		return quota.ProjectClaim{}, fmt.Errorf("cannot locate every PV's data: %w", sets.live.unknown)
	}
	if sets.names[name] {
		return quota.ProjectClaim{}, fmt.Errorf("a PV still uses project name %q", name)
	}
	if sets.live.protects(clean) {
		return quota.ProjectClaim{}, errors.New("a PV's data may be at, under or above this path")
	}
	if sets.live.looksLikeAPVs(clean) {
		return quota.ProjectClaim{}, errors.New("path ends like a PV's path under another base; check --path (the agent's --nfs-base-path), or remove it by hand")
	}
	if err := checkNoSymlink(base, clean); err != nil {
		return quota.ProjectClaim{}, err
	}

	if err := exactLines(id, opts); err != nil {
		return quota.ProjectClaim{}, err
	}

	// D3: project ID 0 is never a real one, so the agent's own conflict reader
	// returns every line naming this path or name, after its structural checks
	// (one name and one path per ID, lines quota.RetireProjects can match).
	claim, err := quota.ConflictingProjects(path, name, 0, opts.ProjectsFile, opts.ProjidFile)
	if err != nil {
		return quota.ProjectClaim{}, err
	}
	if len(claim.IDs) != 1 || claim.IDs[0] != id || len(claim.Paths) != 1 {
		return quota.ProjectClaim{}, fmt.Errorf("path or name is also mapped to other project ids %v", claim.IDs)
	}
	return claim, nil
}
