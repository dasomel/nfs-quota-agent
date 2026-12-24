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
	"log/slog"
	"os"
)

// startupLimit is a limit the start-up snapshot found, and the directory it
// was on.
//
// D1 (#318): the limit is dropped once the path stops being that volume's: a
// PV on it is deleted, orphan removal frees it, no PV names it, or another
// directory is there (os.SameFile, as usageMeasurement.sameSubject). A
// Released PV still names its path. The recorded usage
// (priorUsageFromDisk) stays except on orphan removal: it never decides, it
// only makes the guard read or measure what is there now, so data a deleted
// PV left behind is still guarded. Cost: data written after the start into a
// directory whose limit was dropped is not refused, only reported
// (UsageAboveLimit); a directory recreated behind the agent with the old inode
// number, its PV still there, keeps the old limit. Escape hatch: restart the
// agent.
type startupLimit struct {
	bytes uint64
	dir   os.FileInfo
}

// startupLimitLocked is the start-up limit of the directory now at path, 0 if
// there is none. Caller holds mu.
func (a *QuotaAgent) startupLimitLocked(path string) uint64 {
	limit, ok := a.priorEnforcedFromDisk[path]
	if !ok {
		return 0
	}
	if info, err := os.Lstat(path); err == nil && !os.SameFile(limit.dir, info) {
		delete(a.priorEnforcedFromDisk, path)
		slog.Debug("Dropped the start-up limit of a replaced directory", "path", path)
		return 0
	}
	return limit.bytes
}

// pruneStartupLimits drops the limits of paths no listed PV names, in any
// phase: a deletion the watch missed, or orphan clean-up by an earlier run.
func (a *QuotaAgent) pruneStartupLimits(named map[string]struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for path := range a.priorEnforcedFromDisk {
		if _, ok := named[path]; !ok {
			delete(a.priorEnforcedFromDisk, path)
		}
	}
}
