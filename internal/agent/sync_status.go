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

	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/apis/quota/v1alpha1"
	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
	"github.com/dasomel/nfs-quota-agent/internal/status"
)

// addSyncOutcome counts one PV's result from a full sync (#302). missing says
// the agent skipped it for want of a directory here; annotated is the status
// the listed PV carried.
//
// D1 (#302): the counts are what this agent reached itself, not a tally of PV
// annotations, which another node's agent may have written. pending is a pass
// without a verdict: overlapping paths could not be checked (D16), the XFS
// block size could not be read (D1, #374), or a directory not measured yet on a
// PV that says neither applied nor failed (D13). Cost: counts lag a watch-path
// change until the next full sync. Escape hatch: the PV annotations and Events
// are immediate.
func addSyncOutcome(c *status.PVStatusCounts, err error, missing bool, annotated string) {
	switch {
	case errors.Is(err, ErrHAStandby):
	case errors.Is(err, errOverlapUnknown), errors.Is(err, errBlockSizeUnknown),
		errors.Is(err, errNotMeasuredYet) && annotated != QuotaStatusApplied && annotated != QuotaStatusFailed:
		c.Pending++
	case err != nil:
		addFailed(c, classifyEnforcementError(err))
	case !missing:
		c.Applied++
	}
}

func addFailed(c *status.PVStatusCounts, reason string) {
	if c.Failed == nil {
		c.Failed = make(map[string]int)
	}
	c.Failed[reason]++
}

// demotesMissingLocked reports whether a PV without a directory here is one
// this process limited, and so is marked failed rather than left to the node
// that has it. Caller holds mu.
func (a *QuotaAgent) demotesMissingLocked(pvName, annotated, localPath string) bool {
	return a.appliedQuotas[localPath].pvName == pvName &&
		(annotated == QuotaStatusApplied || annotated == QuotaStatusFailed)
}

// countMissing counts a demoted PV whose directory is gone.
func (a *QuotaAgent) countMissing(c *status.PVStatusCounts, pvName, annotated, localPath string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.demotesMissingLocked(pvName, annotated, localPath) {
		addFailed(c, v1alpha1.ReasonFilesystemUnavailable)
	}
}

// PVStatusCounts returns the last completed full sync's counts, zero before
// the first. The map is never written after it is published.
func (a *QuotaAgent) PVStatusCounts() status.PVStatusCounts {
	if c := a.pvStatusCounts.Load(); c != nil {
		return *c
	}
	return status.PVStatusCounts{}
}

// volumeSnapshot is what one sync found about each local directory: the names
// for the usage metrics, and the PV for the usage events. It is not written
// after it is published.
type volumeSnapshot struct {
	labels  map[string]status.VolumeLabels
	objects map[string]*v1.PersistentVolume // name and UID only
}

// volumeLabels maps each local directory to the PV and claim that name it in
// the usage metrics and events. others is the index of pvs; refused is the PVs
// rejected for a reason that only the apply knows.
//
// D3 (#302): a PV names a directory only if this agent would limit it: managed,
// and its path not refused. Phase is the exception: a released claim keeps the
// name of data that no Bound PV uses. pvpath.Precedes picks among several,
// except that two basename mappings, both Bound or both not, name none: they are two
// guesses, and the wrong one would charge a tenant for another's data. Cost:
// the dashboard names PVs this leaves out. As for quotas, the NFS server of a
// PV is not compared, so another server's PV with the same path is not told
// apart. Escape hatch: processAllNFS=false, or distinct export paths.
func (a *QuotaAgent) volumeLabels(pvs []v1.PersistentVolume, others *volumeDirs, refused map[string]bool) *volumeSnapshot {
	type pick struct {
		pv              *v1.PersistentVolume
		bound, fallback bool
		n               int // candidates in the winner's phase class
	}
	picks := make(map[string]pick, len(pvs))
	for i := range pvs {
		pv := &pvs[i]
		if !a.managesPV(pv) || refused[pv.Name] {
			continue
		}
		local := a.mapPV(pv)
		if local.Path == "" || a.checkPVPath(pv, local.Path) != nil || a.checkPathOverlap(pv, others) != nil {
			continue
		}
		bound := pv.Status.Phase == v1.VolumeBound
		best := picks[local.Path]
		if best.pv != nil && best.bound && !bound {
			continue
		}
		if best.bound != bound {
			best.n = 0
		}
		best.n++
		if best.pv == nil || pvpath.Precedes(pv.Status.Phase, local.Fallback, pv.Name, best.pv.Status.Phase, best.fallback, best.pv.Name) {
			best.pv, best.bound, best.fallback = pv, bound, local.Fallback
		}
		picks[local.Path] = best
	}

	out := &volumeSnapshot{
		labels:  make(map[string]status.VolumeLabels, len(picks)),
		objects: make(map[string]*v1.PersistentVolume, len(picks)),
	}
	for path, best := range picks {
		// A Bound PV of somebody else on the directory ends the released
		// claim's hold on it, without giving that PV a name here.
		if best.fallback && best.n > 1 || !best.bound && len(others.named[path]) > 0 {
			continue
		}
		labels := status.VolumeLabels{PV: best.pv.Name}
		if claim := best.pv.Spec.ClaimRef; claim != nil {
			labels.PVC, labels.Namespace = claim.Name, claim.Namespace
		}
		out.labels[path] = labels
		out.objects[path] = &v1.PersistentVolume{
			ObjectMeta: metav1.ObjectMeta{Name: best.pv.Name, UID: best.pv.UID},
		}
	}
	return out
}

// VolumeLabels returns the last successful full sync's directory names, nil
// before the first. The map is never written after it is published.
//
// D4 (#302): a snapshot, so that a scrape makes no API call and takes no a.mu.
// Cost: a PV that appeared, changed or was deleted since that sync is unnamed
// or named as before until the next one (without limit while syncs fail: an
// empty snapshot on a failed PV list would split every series), and nothing is
// named until the first sync of a process ends. Escape hatch: a shorter
// syncInterval; NFSQuotaSyncStale reports failing syncs.
func (a *QuotaAgent) VolumeLabels() map[string]status.VolumeLabels {
	if snap := a.volumeSnapshot.Load(); snap != nil {
		return snap.labels
	}
	return nil
}

// LimitsEnforcement returns the latest enforcement check's answer. checked is
// false for a standby, before the first check, and while the latest one could
// not decide: an earlier "enforced" is not repeated for it.
func (a *QuotaAgent) LimitsEnforcement() (enforced, checked bool) {
	if !a.HAActive() {
		return false, false
	}
	a.healthMu.RLock()
	defer a.healthMu.RUnlock()
	checked = a.enforcementKnown && !a.enforcementUndecided
	return checked && a.enforcementErr == nil, checked
}
