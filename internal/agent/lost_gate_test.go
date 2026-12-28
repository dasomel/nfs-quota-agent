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
	"os"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
	"github.com/dasomel/nfs-quota-agent/internal/quotapolicy"
)

// Under an unknown policy nothing may move a limit, so a lost line waits.
func TestLostMappingUnknownPolicyWaits(t *testing.T) {
	h := newPolicyHarness(t, selectorPolicy(oneGi))
	h.sync(t)
	writeEmptyProjectMappings(t, h.a)
	// The claim is one whose labels were never read.
	pv := h.pv(t, "pv1")
	pv.Spec.ClaimRef.Name = "unread"
	if _, err := h.client.CoreV1().PersistentVolumes().Update(context.Background(), pv, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	h.failPVCs = true
	before := len(h.runner.callsSnapshot())
	for range 3 {
		h.sync(t)
	}
	for _, c := range h.runner.callsSnapshot()[before:] {
		if len(c.args) > 2 && strings.HasPrefix(c.args[2], "limit ") {
			t.Fatalf("applied under an unknown policy: %v", c.args)
		}
	}
	if h.a.appliedQuotas[h.a.nfsPathToLocal("/exports/pv1")].restore {
		t.Fatal("marked to be restored")
	}
}

// A lost line drifts the claim until the sync that writes it back.
func TestLostMappingDriftedCondition(t *testing.T) {
	h := newPolicyHarness(t, maxPolicy(oneGi))
	h.sync(t)
	writeEmptyProjectMappings(t, h.a)
	for _, want := range []string{"True", "False", "False"} {
		h.sync(t)
		p, err := h.dyn.Resource(quotapolicy.GroupVersionResource).Namespace("default").Get(context.Background(), "cap", metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		assertConditionStatus(t, p, "Drifted", want)
	}
	if data, err := os.ReadFile(h.a.projectsFile); err != nil || len(data) == 0 {
		t.Fatalf("projects = %q, %v", data, err)
	}
}

// Only the PV whose limit the entry holds has it restored.
func TestLostMappingIsTheOwnersOnly(t *testing.T) {
	f := newMappedFixture(t, quota.FSTypeXFS, 1)
	other := f.pv(t, "pv-0").DeepCopy()
	other.Name = "pv-other"
	for range 2 {
		c := &mappingCheck{missing: map[string]string{}}
		f.a.checkMapping(c, other, f.paths[0])
		f.a.finishMappingCheck(c)
	}
	if f.a.appliedQuotas[f.paths[0]].reapply || len(f.a.mappingMissing) != 0 {
		t.Fatalf("entry = %+v, missing = %v", f.a.appliedQuotas[f.paths[0]], f.a.mappingMissing)
	}
}

// The applied ID is taken again only for the same PV object and project name.
func TestLostMappingOwnProjectID(t *testing.T) {
	for name, tc := range map[string]struct {
		uid, project string
		want         bool
	}{
		"same":                 {"", "", true},
		"another PV object":    {uid: "uid-new"},
		"another project name": {project: "renamed"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMappedFixture(t, quota.FSTypeXFS, 1)
			pv := f.pv(t, "pv-0")
			owner := f.a.quotaOwners["pv-0"]
			f.a.knownProjectIDs[owner.projectID] = orphanedProjectIDSentinel
			project := owner.project
			if tc.uid != "" {
				pv.UID = "uid-new"
			}
			if tc.project != "" {
				project = tc.project
			}
			id, ok := f.a.ownProjectIDLocked(pv, f.paths[0], project)
			if ok != tc.want || (ok && id != owner.projectID) {
				t.Fatalf("id = %d, %v; want %v", id, ok, tc.want)
			}
		})
	}
}
