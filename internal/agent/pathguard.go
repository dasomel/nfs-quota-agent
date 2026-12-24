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
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"

	v1 "k8s.io/api/core/v1"

	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
)

// errUnsafePath is the refusal of a PV path no quota may be applied to.
var errUnsafePath = errors.New("unsafe PV path, no quota applied")

// checkPVPath is the one decision whether a quota may be applied to localPath,
// the mapping of pv's path. It refuses a "..", the export itself, anything
// outside it, and a symlink anywhere below the base path: the quota tools and
// the kernel would act on wherever it leads.
//
// D2: links are refused even when they lead back into the export, as the orphan
// clean-up already does (checkNoSymlink). Cost: a volume directory that is a
// link gets no quota. Escape hatch: point the PV at the real directory.
//
// D3: a link swapped in between this check and the quota command is not seen.
// Cost: that race stays open. Escape hatch: none here; the next sync refuses it.
func (a *QuotaAgent) checkPVPath(pv *v1.PersistentVolume, localPath string) error {
	if pvpath.ClimbsUp(pv) {
		return fmt.Errorf("%w: it has a \"..\" component", errUnsafePath)
	}
	base := filepath.Clean(a.nfsBasePath)
	if localPath == base || !pvpath.Contains(base, localPath) {
		return fmt.Errorf("%w: %s is not a directory inside %s", errUnsafePath, localPath, base)
	}
	if err := checkNoSymlink(base, localPath); err != nil {
		// A path that could not be read is a failure, not a verdict on it.
		var pathErr *fs.PathError
		if errors.As(err, &pathErr) {
			return fmt.Errorf("check path %s: %w", localPath, err)
		}
		return fmt.Errorf("%w: %w", errUnsafePath, err)
	}
	return nil
}
