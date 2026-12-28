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

package agent

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
)

var (
	// errPathOverlap is the refusal of a PV whose directory holds, or is mapped
	// by guess onto, another volume's.
	errPathOverlap = errors.New("PV path overlaps another volume, no quota applied")
	// errOverlapUnknown is no verdict either way (D16).
	errOverlapUnknown = errors.New("cannot check for overlapping PV paths")
	// errVolumesNotListed is an attempt that got as far as applying without a
	// PV list; it is run again with one (D15).
	errVolumesNotListed = errors.New("PVs not listed yet")
)

// volumeDir is one PV naming a directory; fallback if only by basename guess.
type volumeDir struct {
	pv       *v1.PersistentVolume
	fallback bool
}

// volumeDirs is one PV list indexed for the overlap check, so that a check
// costs the path's depth plus what actually lies below or above it; err is why
// there is no list.
type volumeDirs struct {
	named map[string][]volumeDir // by directory
	below map[string][]string    // ancestor -> named directories under it
	err   error
}

// mapPV is where the quota of pv goes, "" for a PV without an NFS path.
func (a *QuotaAgent) mapPV(pv *v1.PersistentVolume) pvpath.LocalPath {
	nfsPath := a.getNFSPath(pv)
	if nfsPath == "" {
		return pvpath.LocalPath{}
	}
	return pvpath.ToLocal(nfsPath, a.nfsServerPath, a.nfsBasePath)
}

// occupiedDirs is every directory pv's data can be in, by the same reading of
// the PV the orphan clean-up uses. Repeated slashes are cleaned away on both
// sides of the server path comparison.
func (a *QuotaAgent) occupiedDirs(pv *v1.PersistentVolume) []pvpath.LocalPath {
	paths, _ := pvpath.MountPaths(pv)
	server := filepath.Clean("/" + a.nfsServerPath)
	dirs := make([]pvpath.LocalPath, 0, len(paths))
	for _, path := range paths {
		dirs = append(dirs, pvpath.ToLocal(filepath.Clean("/"+path), server, a.nfsBasePath))
	}
	return dirs
}

// volumeDirs indexes the PVs that can own a directory: every bound one, whether
// or not this agent manages it. One being deleted stays bound while pods can
// still use it.
func (a *QuotaAgent) volumeDirs(pvs []v1.PersistentVolume) *volumeDirs {
	out := &volumeDirs{named: make(map[string][]volumeDir, len(pvs)), below: make(map[string][]string)}
	base := filepath.Clean(a.nfsBasePath)
	for i := range pvs {
		pv := &pvs[i]
		if pv.Status.Phase != v1.VolumeBound {
			continue
		}
		for _, dir := range a.occupiedDirs(pv) {
			if _, known := out.named[dir.Path]; !known {
				// The base path and above are never judged.
				for up := filepath.Dir(dir.Path); up != base && up != filepath.Dir(up); up = filepath.Dir(up) {
					out.below[up] = append(out.below[up], dir.Path)
				}
			}
			out.named[dir.Path] = append(out.named[dir.Path], volumeDir{pv, dir.Fallback})
		}
	}
	return out
}

// otherWhere names a PV other than name on path that match accepts, "" if none.
func (v *volumeDirs) otherWhere(path, name string, match func(*v1.PersistentVolume) bool) string {
	for _, d := range v.named[filepath.Clean(path)] {
		if d.pv.Name != name && match(d.pv) {
			return d.pv.Name
		}
	}
	return ""
}

// hasOther reports whether a PV other than name is on path, one being deleted
// included, by the paths the index holds (basename mapping too).
func (v *volumeDirs) hasOther(path, name string) bool {
	return slices.ContainsFunc(v.named[filepath.Clean(path)], func(d volumeDir) bool { return d.pv.Name != name })
}

// listVolumeDirs lists the PVs for one apply outside a full sync.
//
// D15: the list is taken outside a.mu, and only once an attempt is about to
// apply, so a cached or skipped PV costs no API call; those are judged by the
// full sync, which uses the list its pass started with. A PV created or bound
// after the list is not seen by this apply: a volume above it can be limited,
// or a basename mapping applied onto it, until the next full sync refuses that
// one and applies the cached volumes under it again (refusePath). Cost: that
// window, up to one sync pass, during which XFS and ext4 count the new
// volume's files in the other project. Escape hatch: restart the agent;
// closing it needs a list under a.mu for every apply.
func (a *QuotaAgent) listVolumeDirs(ctx context.Context) *volumeDirs {
	// The queue is drained after ctx is cancelled and still applies.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), orphanRecheckTimeout)
	defer cancel()
	pvs, err := a.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return &volumeDirs{err: fmt.Errorf("list PVs: %w", err)}
	}
	return a.volumeDirs(pvs.Items)
}

// overlaps reports whether other forbids a quota on the directory mapped: it
// lies strictly inside it, or mapped is a basename guess at or inside a
// directory other names exactly. Two direct mappings of one directory, two
// guesses of one, and a volume inside another's are all allowed.
func overlaps(mapped, other pvpath.LocalPath) bool {
	holds := mapped.Path != other.Path && pvpath.Contains(mapped.Path, other.Path)
	guessedOnto := mapped.Fallback && !other.Fallback && pvpath.Contains(other.Path, mapped.Path)
	return holds || guessedOnto
}

// candidates is the named directories that can overlap mapped: those below it
// and, for a basename guess, itself. A guess is one level below the base path,
// and the base path itself never counts (checkPVPath refuses the export).
func (v *volumeDirs) candidates(mapped pvpath.LocalPath) []string {
	dirs := slices.Clip(v.below[mapped.Path])
	if _, ok := v.named[mapped.Path]; ok && mapped.Fallback {
		dirs = append(dirs, mapped.Path)
	}
	return dirs
}

// checkPathOverlap refuses pv if its directory overlaps another volume's.
//
// D17: a volume above others is refused, not the ones inside it, because an XFS
// or ext4 project assignment walks the whole tree; a basename mapping is only a
// guess, so it is refused where a direct one names the directory (which does not
// hand the direct one its mapping, D18). Another volume counts only if its
// directory passes checkPVPath and so exists on this node, which keeps PVs of
// other NFS servers with the same layout from causing refusals. Cost: a PV for
// a team's root gets no quota while volumes exist below it, including one
// created there afterwards, and a server with the very same directories as
// this node still counts. What an earlier version set on a refused PV stays.
// Escape hatch: delete or re-point one of the two PVs; the README's uninstall
// section lists and removes what is left.
func (a *QuotaAgent) checkPathOverlap(pv *v1.PersistentVolume, others *volumeDirs) error {
	if others.err != nil {
		return fmt.Errorf("%w: %w", errOverlapUnknown, others.err)
	}
	mapped := a.mapPV(pv)
	for _, dir := range others.candidates(mapped) {
		for _, other := range others.named[dir] {
			if other.pv.Name == pv.Name || !overlaps(mapped, pvpath.LocalPath{Path: dir, Fallback: other.fallback}) {
				continue
			}
			switch err := a.checkPVPath(other.pv, dir); {
			case err == nil:
				return fmt.Errorf("%w: %s overlaps %s of PV %s",
					errPathOverlap, filepath.Clean(mapped.Path), dir, other.pv.Name)
			case !errors.Is(err, errUnsafePath) && !errors.Is(err, fs.ErrNotExist):
				// Unreadable is not absent: fail and try again.
				return fmt.Errorf("%w: PV %s: %w", errOverlapUnknown, other.pv.Name, err)
			}
			break // the answer is the directory's, whoever names it
		}
	}
	return nil
}

// requireReapplyOverlapped marks the volumes a refused pv may have taken over,
// having been applied from an older list (D15): those cached below localPath
// and, for a basename guess, at it. The next attempt assigns their project
// again. Called on the transition to refused only. Caller holds mu.
func (a *QuotaAgent) requireReapplyOverlapped(pv *v1.PersistentVolume, localPath string) {
	guessed := a.mapPV(pv).Fallback
	for path := range a.appliedQuotas {
		if path == localPath && guessed || path != localPath && pvpath.Contains(localPath, path) {
			a.requireReapply(path)
		}
	}
}
