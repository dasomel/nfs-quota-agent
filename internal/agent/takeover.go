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
	"fmt"
	"log/slog"
	"math"
	"path/filepath"
	"slices"
	"strings"

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/status"
	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// retireStaleMapping removes the project mappings that keep pv from being
// applied, provided nothing in the cluster still uses them: a PVC recreated
// under a stable path gets a new PV name, hence a new project, while the files
// still give the path to the old one. Any doubt returns an error and leaves
// the files alone. Kernel limits are never cleared, so a directory keeps the
// one it had until the retried apply replaces it. Caller holds mu.
func (a *QuotaAgent) retireStaleMapping(ctx context.Context, pv *v1.PersistentVolume, localPath, projectName string, projectID uint32, enforcedBytes int64, reassert bool) error {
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

	paths := []string{filepath.Clean(localPath)}
	for _, p := range claim.Paths {
		paths = append(paths, filepath.Clean(p))
	}
	// Listed now, not from the pass: the owner must be gone at this moment.
	pvs, err := a.client.CoreV1().PersistentVolumes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list PVs: %w", err)
	}
	for i := range pvs.Items {
		other := &pvs.Items[i]
		if other.Name == pv.Name || !a.shouldProcessPV(other) {
			continue
		}
		nfsPath := a.getNFSPath(other)
		if slices.Contains(claim.Names, a.getProjectName(other)) ||
			nfsPath != "" && slices.Contains(paths, filepath.Clean(a.nfsPathToLocal(nfsPath))) {
			return fmt.Errorf("PV %s still uses the mapping", other.Name)
		}
	}

	// The shrink guard, asked while the old mapping still says whose the data
	// is. Re-applying a limit already in force cannot make anything worse.
	if !reassert {
		usage, err := status.GetReportedUsage(a.nfsBasePath, a.fsType, a.projectsFile, a.projidFile)
		if err != nil {
			return fmt.Errorf("read usage: %w", err)
		}
		for _, path := range claim.Paths {
			if used := usage[path]; used > uint64(max(enforcedBytes, 0)) {
				return fmt.Errorf("%w: %s already holds %s, more than the %s requested for PV %s",
					errUnsafeShrink, path, util.FormatBytes(int64(min(used, math.MaxInt64))), util.FormatBytes(enforcedBytes), pv.Name)
			}
		}
	}

	if !a.HAActive() {
		return ErrHAStandby
	}
	if err := quota.RetireProjects(claim, a.projectsFile, a.projidFile, a.stateDir); err != nil {
		return err
	}
	slog.Info("Taking over project mappings left by a deleted volume",
		"pv", pv.Name, "path", localPath, "project", projectName,
		"retiredNames", claim.Names, "retiredPaths", claim.Paths)
	return nil
}
