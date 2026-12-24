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
// without a verdict: overlapping paths could not be checked (D16), or a
// directory not measured yet on a PV that says neither applied nor failed
// (D13). Cost: counts lag a watch-path change until the next full sync. Escape
// hatch: the PV annotations and Events are immediate.
func addSyncOutcome(c *status.PVStatusCounts, err error, missing bool, annotated string) {
	switch {
	case errors.Is(err, ErrHAStandby):
	case errors.Is(err, errOverlapUnknown),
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

// volumeLabels maps each local directory to the PV and claim that name it in
// the usage metrics. Every PV counts, managed here or not, as in the dashboard.
//
// D3 (#302): the dashboard's order (pvpath.Precedes) picks among several PVs,
// except that basename mappings name a directory only when there is a single
// one: two of them are two guesses, and the wrong one would charge a tenant for
// another's data. Cost: the dashboard still shows the first of them by name.
// Escape hatch: set nfsServerPath so that the paths map directly.
func (a *QuotaAgent) volumeLabels(pvs []v1.PersistentVolume) map[string]status.VolumeLabels {
	type pick struct {
		pv       *v1.PersistentVolume
		fallback bool
		n        int
	}
	picks := make(map[string]pick, len(pvs))
	for i := range pvs {
		pv := &pvs[i]
		local := a.mapPV(pv)
		if local.Path == "" || !pvpath.Contains(a.nfsBasePath, local.Path) {
			continue
		}
		best := picks[local.Path]
		if best.pv == nil || pvpath.Precedes(local.Fallback, pv.Name, best.fallback, best.pv.Name) {
			best.pv, best.fallback = pv, local.Fallback
		}
		best.n++
		picks[local.Path] = best
	}

	out := make(map[string]status.VolumeLabels, len(picks))
	for path, best := range picks {
		if best.fallback && best.n > 1 {
			continue
		}
		labels := status.VolumeLabels{PV: best.pv.Name}
		if claim := best.pv.Spec.ClaimRef; claim != nil {
			labels.PVC, labels.Namespace = claim.Name, claim.Namespace
		}
		out[path] = labels
	}
	return out
}

// VolumeLabels returns the last completed full sync's directory names, nil
// before the first. The map is never written after it is published.
//
// D4 (#302): a snapshot, so that a scrape makes no API call and takes no a.mu.
// Cost: a PV that appeared, or changed claim, since that sync is unnamed or
// named as before until the next one, and nothing is named until the first
// sync of a process ends. Escape hatch: a shorter syncInterval.
func (a *QuotaAgent) VolumeLabels() map[string]status.VolumeLabels {
	if m := a.volumeLabelSnapshot.Load(); m != nil {
		return *m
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
