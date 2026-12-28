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
	"io"
	"log/slog"
	"os"

	v1 "k8s.io/api/core/v1"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// The start-up snapshot guards what was on disk at start. A PV that appears
// later can be put on data nobody has looked at: the old PV is deleted, its
// lines and limit are gone, and the data came after the start.
//
// D51 (#385): before the first apply of a PV that was not Bound in this
// process's first full list, with no limit known to be in force, a directory
// that is not empty is measured, unless its own report row shows usage (then
// refused if that does not fit) or a limit. The same goes for a PV whose
// status says failed, UnsafeShrinkRejected, in that list or now, and whose path
// has no limit in the report: a restart must not apply what was refused.
//
// Only evidence refuses: more bytes than the limit, a sum cut short included. A walk that fails with a sum that
// fits applies the limit as before, with a warning, and is not made again.
// Nothing here enters usageRefusals, whose refusals are strict (#379).
// Cost: one directory read per new PV, and one walk for one with data. Data
// that a failed walk did not reach can end up above the limit
// (UsageAboveLimit). A PV created while the agent was down is in the first
// list and, unless refused, is left to the start-up snapshot. A status written
// over the refusal before a restart loses it. A status set by hand costs a look,
// and can leave a PV without a limit only where its data is over the size.
// Escape hatch: raise the capacity; or remove the status annotations and
// restart the agent. A restart alone helps only where no walk can finish, what
// it counted fits and the start-up snapshot saw no more than the size.

// newPVLocked says whether pv appeared after the first full list and nothing
// was applied for it yet. Without that list nothing is new. Caller holds mu.
func (a *QuotaAgent) newPVLocked(pv *v1.PersistentVolume) bool {
	if a.boundAtStart == nil {
		return false
	}
	if _, ok := a.boundAtStart[pv.UID]; ok {
		return false
	}
	return !a.appliedHereLocked(pv)
}

func (a *QuotaAgent) appliedHereLocked(pv *v1.PersistentVolume) bool {
	owner, ok := a.quotaOwners[pv.Name]
	return ok && owner.uid == pv.UID
}

// shrinkRefused says whether pv's status keeps a refusal over its data.
func shrinkRefused(pv *v1.PersistentVolume) bool {
	return pv.Annotations[AnnotationQuotaStatus] == QuotaStatusFailed &&
		pv.Annotations[AnnotationQuotaStatusReason] == v1alpha1.ReasonUnsafeShrinkRejected
}

// looksAtLocked says whether D51 applies to pv, asked only where nothing is
// known to be in force for localPath. Caller holds mu.
func (a *QuotaAgent) looksAtLocked(pv *v1.PersistentVolume, localPath string, snap *passUsageSnapshot) bool {
	if a.boundAtStart == nil || a.appliedHereLocked(pv) {
		return false
	}
	refusedAtStart, atStart := a.boundAtStart[pv.UID]
	if !atStart {
		return true
	}
	if !refusedAtStart && !shrinkRefused(pv) {
		return false
	}
	// Without a start-up snapshot a limit in force is only in the report.
	limit, _ := a.liveLimit(localPath, snap)
	return limit == 0
}

// emptyDirectory reads at most one entry, so its cost does not grow with the
// directory. False also when path cannot be read.
func emptyDirectory(path string) bool {
	f, err := os.Open(path) // #nosec G304 -- a volume directory under the export, checked by checkPVPath
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	_, err = f.Readdirnames(1)
	return errors.Is(err, io.EOF)
}

// ownRowUsage is what localPath's own report row (D20) holds. ok is false
// without one that shows usage or a limit: a row with neither says nothing
// about data written before the directory got its project ID. Caller holds mu.
//
// It reads the report itself, not through the pass's snapshot: that one
// remembers which paths had a row, and this read comes before the apply that
// gives localPath one. Cost: up to two report commands for a new PV with data.
func (a *QuotaAgent) ownRowUsage(localPath string) (used uint64, ok bool) {
	used, ok, err := a.currentUsageBytes(localPath)
	if err != nil || !ok || a.fsType != quota.FSTypeBtrfs && a.rowNotOfDirectory(localPath) != "" {
		return 0, false
	}
	if used == 0 {
		limit, known := a.liveLimit(localPath, nil)
		return 0, known && limit > 0
	}
	return used, true
}

// checkNewPV is the look of D51. refusal is why the limit must not be applied.
// err ends the attempt without a verdict: a walk is needed (D3), or the
// directory is no longer the one that was walked (D7). Caller holds mu.
func (a *QuotaAgent) checkNewPV(pv *v1.PersistentVolume, localPath string, sizeBytes, enforcedBytes int64, fresh *usageMeasurement) (refusal, err error) {
	limit := uint64(enforcedBytes) // #nosec G115 -- a PV size, never negative
	tooMuch := func(m usageMeasurement) error {
		holds := util.FormatBytes(int64(m.used)) // #nosec G115 -- allocated blocks of one directory
		if m.err != nil {
			holds = "at least " + holds
		}
		return refuseApply("PV %s has no limit and its directory %s holds %s, more than the requested %s (enforced as %s)",
			pv.Name, localPath, holds, util.FormatBytes(sizeBytes), util.FormatBytes(enforcedBytes))
	}
	last, looked := a.usageLooks[localPath]
	looked = looked && last.sameSubject(pv.UID, localPath)
	var m usageMeasurement
	switch {
	case fresh != nil && fresh.path == localPath:
		m = *fresh
	case looked && last.accepted && last.used <= limit:
		return nil, nil
	case looked && last.used > limit && last.reusable(pv.UID, localPath, a.usageNow()):
		return tooMuch(last), nil
	default:
		// A look that found too much is walked again, whatever a row says now.
		if !looked {
			if emptyDirectory(localPath) {
				return nil, nil
			}
			if used, ok := a.ownRowUsage(localPath); ok {
				if used <= limit {
					return nil, nil
				}
				return fmt.Errorf("%w: new quota %s (enforced as %s) is below current usage %s for PV %s",
					errUnsafeShrink, util.FormatBytes(sizeBytes), util.FormatBytes(enforcedBytes), util.FormatBytes(int64(used)), pv.Name), nil // #nosec G115 -- above a positive int64, shown only
			}
		}
		return nil, &measurementNeededError{path: localPath}
	}
	if errors.Is(m.err, errNotMeasuredYet) {
		if looked && last.used > limit {
			return tooMuch(last), nil
		}
		return refuseApply("PV %s has no limit and its directory %s is %w", pv.Name, localPath, m.err), nil
	}
	if m.dir != nil {
		if err := sameDirectory(m.dir, localPath); err != nil {
			return nil, fmt.Errorf("PV %s: %w", pv.Name, err)
		}
	}
	switch {
	case m.used > limit:
		a.usageLooks[localPath] = m
		return tooMuch(m), nil
	case m.err != nil:
		m.accepted = true
		a.usageLooks[localPath] = m
		slog.Warn("Applying a quota without knowing what the directory holds: it could not be measured",
			"pv", pv.Name, "path", localPath, "requested", util.FormatBytes(sizeBytes),
			"measuredSoFar", util.FormatBytes(int64(m.used)), "error", m.err) // #nosec G115 -- at most limit
	}
	return nil, nil
}
