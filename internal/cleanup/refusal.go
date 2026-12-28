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
	"os"
	"path/filepath"
	"slices"
	"strings"

	v1 "k8s.io/api/core/v1"

	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
)

// refusal is why nothing may be removed on this PV list, nil if it may.
//
// D6: the list must show that it belongs to this export: at least one listed
// PV either has a project name found in projid, or has an NFS path under
// --nfs-server-path (never the basename fallback) that maps below, not to,
// --path and is there either as a directory or as a path in the projects file.
// Reason: an empty list, or another or rebuilt cluster's, makes every project
// look unused. Cost: after the last NFS PV of this export is deleted the run is
// refused until the operator confirms; a foreign PV that happens to share a
// directory or volume name passes. A PV that D16 discounts counts for neither,
// by name or path. Reason: the record confirms the flags, not --kubeconfig, and
// a restore or staging cluster with a restored copy of one volume would pass.
// Cost: an export whose only such PVs are these needs the override. Escape
// hatch: --allow-empty-pv-list.
func refusal(sets *activeSets, basePath string, projects, projids map[string]string, opts Options) error {
	if err := contradiction(sets, basePath, projects, projids, opts); err != nil {
		return err
	}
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
	against := misplaced(sets, basePath, projects, projids, opts)
	for i := range sets.pvs {
		pv := &sets.pvs[i]
		// contradiction let it pass, so D16 discounted it.
		if against(pv) != nil {
			continue
		}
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

// D12: a PV the agent marked applied, whose project the files record only at
// another path than the flags give it, proves --path or --nfs-server-path wrong,
// and a wrong base makes live directories look unused. Only "applied" volumes
// count: a volume recreated under its old name elsewhere keeps the old mapping
// until the agent applies it. Reason: the agent computes the same path from the
// same flags. Cost: with no applied, mapped volume nothing is detected; a PV
// restored with its annotations at a new path refuses the run until the agent
// applies it. Escape hatch: let the agent sync, or the manual procedure in the
// README; --allow-empty-pv-list does not override it.
//
// D16: once the agent's record confirms the values (D15), a PV that is not
// Bound is no evidence against them. Reason: the agent never applies it, so one
// restored with its annotations at a new path would refuse the command for
// good. Cost: with a stale record that matches the flags, only Bound PVs can
// show that they are wrong; and a foreign cluster with a restored copy passes if
// some other PV of it satisfies D6. The discounted PV itself does not (see
// refusal). Without a record D12 counts every PV. Escape hatch: delete a stale
// record.
func contradiction(sets *activeSets, basePath string, projects, projids map[string]string, opts Options) error {
	against := misplaced(sets, basePath, projects, projids, opts)
	for i := range sets.pvs {
		pv := &sets.pvs[i]
		if opts.confirmed && pv.Status.Phase != v1.VolumeBound {
			continue
		}
		if err := against(pv); err != nil {
			return err
		}
	}
	return nil
}

// misplaced returns D12's test of one PV: what it says against the flags, nil
// if nothing.
func misplaced(sets *activeSets, basePath string, projects, projids map[string]string, opts Options) func(*v1.PersistentVolume) error {
	mapped := map[string][]string{} // project name to its projects-file paths
	for id, name := range projids {
		if path, ok := projects[id]; ok {
			mapped[name] = append(mapped[name], filepath.Clean(path))
		}
	}
	computed := func(pv *v1.PersistentVolume) string {
		nfsPath := pvpath.NFSPath(pv)
		if nfsPath == "" {
			return ""
		}
		return filepath.Clean(pvpath.ToLocal(nfsPath, opts.NfsServerPath, filepath.Clean(basePath)).Path)
	}
	agrees := map[string]bool{}
	for i := range sets.pvs {
		name := projectName(&sets.pvs[i])
		if slices.Contains(mapped[name], computed(&sets.pvs[i])) {
			agrees[name] = true
		}
	}
	return func(pv *v1.PersistentVolume) error {
		name, path := projectName(pv), computed(pv)
		if pv.Annotations[quotaStatusAnnotation] != quotaStatusApplied || path == "" || len(mapped[name]) == 0 || agrees[name] {
			return nil
		}
		slices.Sort(mapped[name])
		return fmt.Errorf("PV %s: the projects file has project %s at %s, but --path and --nfs-server-path put the volume at %s; check both flags", pv.Name, name, strings.Join(mapped[name], ", "), path)
	}
}
