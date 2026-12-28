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
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/status"
	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// retireStaleMapping removes the project mappings that keep pv from being
// applied, provided nothing in the cluster still uses them: a PVC recreated
// under a stable path gets a new PV name, hence a new project, while the files
// still give the path to the old one. Any doubt returns an error and leaves
// the files alone. Kernel limits are never cleared, and the retried apply puts
// its limit on the new ID before moving the directory there, so a failure
// leaves the directory limited. Caller holds mu.
func (a *QuotaAgent) retireStaleMapping(ctx context.Context, pv *v1.PersistentVolume, localPath, projectName string, projectID uint32, enforcedBytes int64, reassert bool, fresh *usageMeasurement) error {
	claim, err := quota.ConflictingProjects(localPath, projectName, projectID, a.projectsFile, a.projidFile)
	if err != nil {
		return err
	}

	// Only names getProjectName derives are known to have been a PV's. A
	// custom nfs.io/project-name looks like an administrator's project.
	for _, name := range claim.Names {
		if !strings.HasPrefix(name, derivedProjectPrefix) {
			return fmt.Errorf("project %q was not derived by this agent (custom nfs.io/project-name, or an administrator's project)", name)
		}
	}

	// An administrator may use the same prefix: the ID must also be one this
	// agent derives for the name, and the directory one it could have served.
	for id, name := range claim.NameOf {
		if !a.derivedProjectID(name, id) {
			return fmt.Errorf("project id %s is not one this agent derives for %q", id, name)
		}
	}
	base := filepath.Clean(a.nfsBasePath)
	for _, path := range claim.Paths {
		if filepath.Clean(path) == base || !pvpath.Contains(base, path) {
			return fmt.Errorf("path %s is not inside %s", path, base)
		}
	}

	paths := []string{filepath.Clean(localPath)}
	for _, p := range claim.Paths {
		paths = append(paths, filepath.Clean(p))
	}
	// Listed now, not from the pass: the owner must be gone at this moment.
	// Bounded: this runs under mu, and again for each refused PV on each pass.
	ctx, cancel := context.WithTimeout(ctx, orphanRecheckTimeout)
	defer cancel()
	pvs, err := a.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list PVs: %w", err)
	}
	listed := false
	for i := range pvs.Items {
		other := &pvs.Items[i]
		// Every bound PV uses its data, whether or not this agent manages it.
		if other.Status.Phase != v1.VolumeBound {
			continue
		}
		var otherPath string
		if nfsPath := a.getNFSPath(other); nfsPath != "" {
			otherPath = filepath.Clean(a.nfsPathToLocal(nfsPath))
		}
		if other.Name == pv.Name && other.UID == pv.UID && otherPath == paths[0] && a.shouldProcessPV(other) {
			listed = true
			continue
		}
		// D18: a volume reaching the path only by basename is a user too, even
		// against a claimant that names it and though checkPathOverlap refuses
		// that volume: which of the two is legitimate is a guess, and a wrong
		// nfsServerPath makes every volume a basename one. Cost: a standoff,
		// the claimant stays failed (XFS and ext4) and the basename volume is
		// PathOverlap with the limit it has. Escape hatch: an administrator
		// deletes or re-points the basename PV.
		if slices.Contains(claim.Names, a.getProjectName(other)) || slices.Contains(paths, otherPath) {
			return fmt.Errorf("PV %s still uses the mapping", other.Name)
		}
	}
	if !listed {
		return fmt.Errorf("PV %s is no longer listed as it was on this path", pv.Name)
	}

	// The shrink guard, asked while the old mapping still says whose the data
	// is. Re-applying a limit already in force cannot make anything worse.
	// D52: a claimed directory under no limit takes the new one whatever the old
	// project holds (noLimitToKeep). The claim's lines go, but kernel limits and
	// other paths' tags are never cleared, so their files keep their limit. A
	// path inside the claimed directory is still looked at: the apply moves its
	// files.
	claimed := paths[0]
	others := slices.DeleteFunc(slices.Clone(paths[1:]), func(p string) bool { return p == claimed })
	// The claimed path last: its walk is only made once nothing else refuses,
	// so a refusal elsewhere does not walk it every sync.
	checked := append(others, claimed)
	if !reassert && a.noLimitToKeep(claimed, projectID, uint64(max(enforcedBytes, 0))) {
		checked = slices.DeleteFunc(others, func(p string) bool { return !pvpath.Contains(claimed, p) })
	}
	if !reassert && len(checked) > 0 {
		usage, err := status.GetReportedUsage(a.nfsBasePath, a.fsType, a.projectsFile, a.projidFile)
		if err != nil {
			return fmt.Errorf("read usage: %w", err)
		}
		for _, path := range checked {
			used, found := usage[path]
			// A row that refuses is taken as it is; one that would approve
			// counts only for the directory's own project (D20).
			if found && used <= math.MaxInt64 && int64(used) <= enforcedBytes && a.fsType != quota.FSTypeBtrfs {
				found = a.rowNotOfDirectory(path) == ""
			}
			switch {
			case found:
			case path == claimed:
				// No row is not "empty": ask the directory, as the guard does,
				// without mu and within its bounds (measurementOf).
				m, needed := a.measurementOf(pv.UID, localPath, enforcedBytes, fresh)
				switch {
				case needed != nil:
					return needed
				case errors.Is(m.err, errNotMeasuredYet):
					return fmt.Errorf("%w: %s is %w", errUnsafeShrink, path, m.err)
				case m.err != nil:
					return fmt.Errorf("%w: measure %s: %w", errUnsafeShrink, path, m.err)
				}
				used = m.used
			default:
				// D22 (#371): another path of the claim is usually gone, and
				// then holds nothing. One that is there is not walked: that
				// would be a second walk in one attempt, or one under mu.
				// Cost: the takeover is refused, where the claimed directory
				// is under a limit or the path is inside it (D52). Escape
				// hatch: remove that path's lines by hand.
				if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
					return fmt.Errorf("%w: %s, which the old mapping also names, is there and its usage is unknown; remove its lines by hand",
						errUnsafeShrink, path)
				}
				used = 0
			}
			if used > math.MaxInt64 {
				return fmt.Errorf("%w: implausible usage of %s", errUnsafeShrink, path)
			}
			if size := int64(used); size > enforcedBytes {
				return fmt.Errorf("%w: %s already holds %s, more than the %s requested for PV %s",
					errUnsafeShrink, path, util.FormatBytes(size), util.FormatBytes(enforcedBytes), pv.Name)
			}
		}
	}

	if !a.HAActive() {
		return ErrHAStandby
	}
	// The list and the usage read take time: ask about the path again.
	if err := a.checkPVPath(pv, localPath); err != nil {
		return err
	}
	if err := a.checkPathOverlap(pv, a.volumeDirs(pvs.Items)); err != nil {
		return err
	}
	mapped := a.mappedPaths()
	err = quota.RetireProjects(claim, a.projectsFile, a.projidFile, a.stateDir)
	a.recordRetired(claim, mapped, localPath, pv.Name, err)
	if err != nil {
		return err
	}
	// What was cached for a retired path is no proof of anything now; the
	// size stays for the shrink guard.
	for _, path := range claim.Paths {
		if entry, ok := a.appliedQuotas[path]; ok {
			entry.pvName, entry.reapply = "", true
			a.appliedQuotas[path] = entry
		}
	}
	slog.Info("Taking over project mappings left by a deleted volume",
		"pv", pv.Name, "path", localPath, "project", projectName,
		"retiredNames", claim.Names, "retiredPaths", claim.Paths)
	return nil
}

// derivedProjectID reports whether id lies where generateProjectID looks for a
// free one for name: its hash and the probes after it.
func (a *QuotaAgent) derivedProjectID(name, id string) bool {
	n, err := strconv.ParseUint(id, 10, 32)
	return err == nil && uint32(n)-a.hashProjectName(name) < maxProjectIDProbe
}
