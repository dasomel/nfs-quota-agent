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
	"fmt"
	"testing"

	v1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func benchPVs(n int) (*QuotaAgent, []v1.PersistentVolume) {
	a := NewQuotaAgent(fake.NewSimpleClientset(), "/export", "/data", "nfs.csi.k8s.io")
	pvs := make([]v1.PersistentVolume, n)
	for i := range pvs {
		pvs[i] = *newBoundPV(fmt.Sprintf("pv-%d", i), fmt.Sprintf("/data/ns-%d/pvc-%d", i%50, i), 1)
	}
	return a, pvs
}

// One overlap check against a list of 5,000 volumes, none overlapping.
func BenchmarkPathOverlapCheck5000(b *testing.B) {
	a, pvs := benchPVs(5000)
	others := a.volumeDirs(pvs)
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		if err := a.checkPathOverlap(&pvs[i%len(pvs)], others); err != nil {
			b.Fatal(err)
		}
	}
}

// Preparing one list of 5,000 volumes for the checks.
func BenchmarkPathOverlapPrepare5000(b *testing.B) {
	a, pvs := benchPVs(5000)
	b.ReportAllocs()
	for b.Loop() {
		a.volumeDirs(pvs)
	}
}
