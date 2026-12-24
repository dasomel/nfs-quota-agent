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

// Package pvpath is the single source of truth for mapping a Kubernetes
// PersistentVolume to an NFS server-side path and, from there, to the local
// path where the agent applies filesystem quotas. Prior to this package the
// same logic was hand-rolled three times (agent, ui, cleanup) and one copy
// — cleanup — was missing CSI NFS support entirely, letting cleanup treat
// live CSI-backed volumes as orphaned. Callers that need path identity
// (e.g. deciding whether it is safe to delete something) must use Contains
// rather than string prefix checks — see its doc comment for why.
package pvpath

import (
	"path/filepath"
	"slices"
	"strings"

	v1 "k8s.io/api/core/v1"
)

// NFSPath extracts the NFS server-side export path from a PersistentVolume.
// It supports native NFS volumes (Spec.NFS.Path) and CSI NFS volumes
// (Spec.CSI.VolumeAttributes "share" + "subDir"/"subdir"). "subDir" takes
// precedence over the lowercase "subdir" when both are set. When only
// "share" is present, it falls back to joining the share with the PV name,
// matching how most CSI NFS provisioners lay out subdirectories. Returns ""
// when the PV has neither a recognizable native nor CSI NFS source.
func NFSPath(pv *v1.PersistentVolume) string {
	if pv.Spec.NFS != nil {
		return pv.Spec.NFS.Path
	}

	if pv.Spec.CSI != nil && pv.Spec.CSI.VolumeAttributes != nil {
		share := pv.Spec.CSI.VolumeAttributes["share"]
		subdir := pv.Spec.CSI.VolumeAttributes["subDir"]
		if subdir == "" {
			subdir = pv.Spec.CSI.VolumeAttributes["subdir"]
		}
		if share != "" && subdir != "" {
			return filepath.Join(share, subdir)
		}
		if share != "" {
			return filepath.Join(share, pv.Name)
		}
	}

	return ""
}

// MountPaths returns every server path pv's data can be mounted from. It is for
// cleanup only and errs towards more paths; quota mapping uses NFSPath.
// noShare reports a CSI volume without a usable share, whose data could be
// anywhere if it belongs to an NFS driver.
func MountPaths(pv *v1.PersistentVolume) (paths []string, noShare bool) {
	if pv.Spec.NFS != nil {
		return plainPath(pv.Spec.NFS.Path), false
	}
	// These reach the export through the NFS server's own disk.
	if pv.Spec.Local != nil {
		return plainPath(pv.Spec.Local.Path), false
	}
	if pv.Spec.HostPath != nil {
		return plainPath(pv.Spec.HostPath.Path), false
	}
	if pv.Spec.CSI == nil {
		return nil, false
	}

	// csi-driver-nfs lowercases attribute keys, and which of two keys differing
	// only in case wins is random.
	var shares, subDirs []string
	for key, value := range pv.Spec.CSI.VolumeAttributes {
		if value == "" {
			continue
		}
		key = strings.ToLower(key)
		if (key == "share" || key == "subdir") && hasDotDot(value) {
			return []string{"/"}, false
		}
		switch key {
		case "share":
			shares = append(shares, value)
		case "subdir":
			subDirs = append(subDirs, value)
		}
	}

	for _, share := range shares {
		if len(subDirs) == 0 {
			// csi-driver-nfs mounts the share itself; other layouts use a
			// directory named after the PV.
			paths = append(paths, share, filepath.Join(share, pv.Name))
		}
		for _, subDir := range subDirs {
			// The driver expands placeholders at mount time, so all that is
			// known is that the data is under the share.
			if strings.Contains(subDir, "${") {
				paths = append(paths, share)
			} else {
				paths = append(paths, filepath.Join(share, subDir))
			}
		}
	}
	return paths, len(shares) == 0
}

func plainPath(path string) []string {
	if hasDotDot(path) {
		return []string{"/"}
	}
	return []string{path}
}

// ClimbsUp reports whether a raw value NFSPath builds pv's path from has a ".."
// component. It has to be asked of the raw values: NFSPath cleans the CSI ones.
func ClimbsUp(pv *v1.PersistentVolume) bool {
	if pv.Spec.NFS != nil {
		return hasDotDot(pv.Spec.NFS.Path)
	}
	if pv.Spec.CSI == nil {
		return false
	}
	attrs := pv.Spec.CSI.VolumeAttributes
	return hasDotDot(attrs["share"]) || hasDotDot(attrs["subDir"]) || hasDotDot(attrs["subdir"])
}

// hasDotDot reports whether path has a ".." component. Where that leads depends
// on symlinks on the server, so cleaning it away could name the wrong
// directory; MountPaths answers "/", which protects everything.
func hasDotDot(path string) bool {
	return slices.Contains(strings.Split(path, "/"), "..")
}

// LocalPath is the result of mapping an NFS server-side path to a local
// mount path.
type LocalPath struct {
	// Path is the resolved local path.
	Path string
	// Fallback is true when nfsPath was not at or under nfsServerPath, so the
	// mapping fell back to joining nfsPath's basename onto nfsBasePath. A
	// fallback-derived path is ambiguous — two different nfsPaths that only
	// share a basename resolve to the same local path — so callers that
	// need certainty (e.g. cleanup deciding what to delete) must treat a
	// Fallback result as untrustworthy rather than authoritative.
	Fallback bool
}

// ToLocal converts an NFS server-side path to its local mount path by
// stripping the nfsServerPath prefix and joining the remainder onto
// nfsBasePath. When nfsPath is not nfsServerPath or under it, it falls
// back to joining just the basename onto nfsBasePath and reports
// Fallback=true so the caller can decide how much to trust the result.
func ToLocal(nfsPath, nfsServerPath, nfsBasePath string) LocalPath {
	// D1: the prefix must end at a path component, so "/data-other/x" is not
	// under "/data". Cost: such a path now takes the basename mapping. Escape
	// hatch: set nfsServerPath to a directory that really contains the volumes.
	root := strings.TrimRight(nfsServerPath, "/")
	rest, ok := strings.CutPrefix(nfsPath, root)
	if ok && (root == "" || rest == "" || strings.HasPrefix(rest, "/")) {
		return LocalPath{Path: filepath.Join(nfsBasePath, rest)}
	}
	return LocalPath{
		Path:     filepath.Join(nfsBasePath, filepath.Base(nfsPath)),
		Fallback: true,
	}
}

// Precedes orders the PVs that map to one directory, for whoever has to name a
// single one (the dashboard, the usage metric labels): a Bound PV first, then a
// Released one, whose claim's data is still there, then any other phase; within
// a phase rank a direct mapping before a basename one (LocalPath.Fallback),
// then PV name.
func Precedes(aPhase v1.PersistentVolumePhase, aFallback bool, aName string,
	bPhase v1.PersistentVolumePhase, bFallback bool, bName string) bool {
	if a, b := phaseRank(aPhase), phaseRank(bPhase); a != b {
		return a > b
	}
	if aFallback != bFallback {
		return !aFallback
	}
	return aName < bName
}

func phaseRank(phase v1.PersistentVolumePhase) int {
	switch phase {
	case v1.VolumeBound:
		return 2
	case v1.VolumeReleased:
		return 1
	}
	return 0
}

// Contains reports whether target is root itself or a descendant of root,
// comparing cleaned paths via filepath.Rel rather than a string prefix
// check. A naive strings.HasPrefix(target, root) is unsafe for this
// decision in two ways: it treats "/export/../etc" (which escapes root) as
// contained because ".." has not been resolved, and it treats "/exportfoo"
// (a sibling, not a child) as contained because it merely starts with the
// same characters. filepath.Rel compares cleaned path components instead,
// so both cases are correctly rejected.
func Contains(root, target string) bool {
	cleanRoot := filepath.Clean(root)
	cleanTarget := filepath.Clean(target)

	rel, err := filepath.Rel(cleanRoot, cleanTarget)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
