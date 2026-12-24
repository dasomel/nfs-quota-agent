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

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
)

// errPathOverlap is the refusal of a PV whose directory holds, or is mapped by
// guess onto, another volume's.
var errPathOverlap = errors.New("PV path overlaps another volume, no quota applied")

// volumeDir is where one PV is mapped on this node.
type volumeDir struct {
	pv *v1.PersistentVolume
	pvpath.LocalPath
}

// volumeDirs is one PV list as the overlap check sees it; err is why there is
// none.
type volumeDirs struct {
	dirs []volumeDir
	err  error
}

// mapPV is where pv's path is mapped, "" for a PV without an NFS path.
func (a *QuotaAgent) mapPV(pv *v1.PersistentVolume) pvpath.LocalPath {
	nfsPath := a.getNFSPath(pv)
	if nfsPath == "" {
		return pvpath.LocalPath{}
	}
	return pvpath.ToLocal(nfsPath, a.nfsServerPath, a.nfsBasePath)
}

// volumeDirs keeps the PVs that can own a directory: bound, not being deleted,
// with an NFS path, whether or not this agent manages them.
func (a *QuotaAgent) volumeDirs(pvs []v1.PersistentVolume) *volumeDirs {
	out := &volumeDirs{}
	for i := range pvs {
		pv := &pvs[i]
		if pv.Status.Phase != v1.VolumeBound || pv.DeletionTimestamp != nil {
			continue
		}
		if mapped := a.mapPV(pv); mapped.Path != "" {
			out.dirs = append(out.dirs, volumeDir{pv, mapped})
		}
	}
	return out
}

// listVolumeDirs lists the PVs for one apply outside a full sync.
//
// D15: the list is taken before a.mu, so no API call is added under the lock.
// A full sync uses the list its pass started with. A PV created or bound after
// the list is not seen by this apply: a volume above it can be limited, or a
// basename mapping applied onto it, until the next full sync refuses that one.
// What that apply set stays. If the new volume was applied first, XFS and ext4
// leave its files in the other project until it is applied again (a resize or
// an agent restart). Cost: that window, up to one sync pass. Escape hatch:
// restart the agent; closing it needs a list under a.mu for every apply.
func (a *QuotaAgent) listVolumeDirs(ctx context.Context) *volumeDirs {
	ctx, cancel := context.WithTimeout(ctx, orphanRecheckTimeout)
	defer cancel()
	pvs, err := a.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return &volumeDirs{err: fmt.Errorf("list PVs to check for overlapping paths: %w", err)}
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

// checkPathOverlap refuses pv if its directory overlaps another volume's.
//
// D17: a volume above others is refused, not the ones inside it, because an XFS
// or ext4 project assignment walks the whole tree; a basename mapping is only a
// guess, so it gives way to a direct one. Another volume counts only if its
// directory passes checkPVPath and so exists on this node, which keeps PVs of
// other NFS servers with the same layout from causing refusals. Cost: a PV for
// a team's root gets no quota while volumes exist below it, and a server with
// the very same directories as this node still counts. What an earlier version
// set on a refused PV stays. Escape hatch: delete or re-point one of the two
// PVs; the README's uninstall section lists and removes what is left.
func (a *QuotaAgent) checkPathOverlap(pv *v1.PersistentVolume, others *volumeDirs) error {
	if others.err != nil {
		return others.err
	}
	mapped := a.mapPV(pv)
	for _, other := range others.dirs {
		if other.pv.Name == pv.Name || !overlaps(mapped, other.LocalPath) {
			continue
		}
		switch err := a.checkPVPath(other.pv, other.Path); {
		case errors.Is(err, errUnsafePath), errors.Is(err, fs.ErrNotExist):
			continue
		case err != nil:
			// Unreadable is not absent: fail and try again.
			return fmt.Errorf("check PV %s: %w", other.pv.Name, err)
		}
		return fmt.Errorf("%w: %s overlaps %s of PV %s",
			errPathOverlap, filepath.Clean(mapped.Path), other.Path, other.pv.Name)
	}
	return nil
}
