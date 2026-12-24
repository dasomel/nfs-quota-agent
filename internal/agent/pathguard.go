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
	"os"
	"path/filepath"
	"syscall"

	v1 "k8s.io/api/core/v1"

	"github.com/dasomel/nfs-quota-agent/internal/events"
	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
)

// errUnsafePath is the refusal of a PV path no quota may be applied to.
var errUnsafePath = errors.New("unsafe PV path, no quota applied")

// checkPVPath is the one decision whether a quota may be applied to localPath,
// the mapping of pv's path. It refuses a "..", the export itself, a symlink
// anywhere below the base path (the quota tools and the kernel would act on
// wherever it leads) and anything that is not a directory. Without a ".."
// localPath cannot lie outside the base path: the mapping joins onto it.
//
// D2: links are refused even when they lead back into the export, as the orphan
// clean-up already does (checkNoSymlink). Cost: a volume directory that is a
// link gets no quota. Escape hatch: point the PV at the real directory.
//
// D3: the check is repeated right before every write of the mappings and every
// apply, because a PV list or a directory walk can run since the first one.
// That narrows the window for a swapped-in link to the commands of one apply;
// it does not close it, and a link swapped back afterwards is never noticed.
// Cost: that race stays open. Escape hatch: none here; closing it needs quota
// tooling that works on file descriptors, which the quota binaries do not offer.
func (a *QuotaAgent) checkPVPath(pv *v1.PersistentVolume, localPath string) error {
	if pvpath.ClimbsUp(pv) {
		return fmt.Errorf("%w: it has a \"..\" component", errUnsafePath)
	}
	base := filepath.Clean(a.nfsBasePath)
	if localPath == base {
		return fmt.Errorf("%w: %s is the export itself", errUnsafePath, base)
	}
	if err := checkNoSymlink(base, localPath); err != nil {
		// A path that could not be read is a failure, not a verdict on it.
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			return fmt.Errorf("check path %s: %w", localPath, err)
		}
		return fmt.Errorf("%w: %w", errUnsafePath, err)
	}
	// With no link on the way, a directory here means directories all the way.
	info, err := os.Lstat(localPath)
	switch {
	case errors.Is(err, syscall.ENOTDIR), err == nil && !info.IsDir():
		return fmt.Errorf("%w: %s is not a directory", errUnsafePath, localPath)
	case err != nil:
		return fmt.Errorf("check path %s: %w", localPath, err)
	}
	return nil
}

// refusePath records that checkPVPath or checkPathOverlap refused pv's path
// and returns the error for the caller to pass on. Caller holds mu.
func (a *QuotaAgent) refusePath(ctx context.Context, pv *v1.PersistentVolume, nfsPath, localPath, correlationID string, err error) error {
	// Only this PV's own entry: another PV may rightly own the same path.
	if a.appliedQuotas[localPath].pvName == pv.Name {
		a.requireReapply(localPath)
	}
	warnedPVs := a.unsafePathWarned
	if errors.Is(err, errPathOverlap) {
		warnedPVs = a.overlapWarned
	}
	if _, warned := warnedPVs[pv.Name]; !warned {
		warnedPVs[pv.Name] = struct{}{}
		if errors.Is(err, errPathOverlap) {
			a.requireReapplyOverlapped(pv, localPath)
		}
		slog.Warn("Not applying quota: PV path refused",
			"pv", pv.Name, "nfsPath", nfsPath, "path", localPath, "error", err, "correlation_id", correlationID)
		a.eventRecorder.Event(pv, events.TypeWarning, events.QuotaApplyFailed,
			"Quota for PV %s is not applied: %v", pv.Name, err)
	}
	a.markFailed(ctx, pv, localPath, correlationID, err)
	return fmt.Errorf("PV %s: %w", pv.Name, err)
}
