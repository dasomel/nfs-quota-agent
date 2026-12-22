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

package metrics

import (
	"os/exec"
	"regexp"
	"testing"
)

// The chart decides which of this package's endpoints restarts the agent. An
// agent that is not Ready (limits not enforced) must keep running, so only
// readiness may use /ready.
func TestChartProbePaths(t *testing.T) {
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm not installed")
	}
	out, err := exec.Command("helm", "template", "../../charts/nfs-quota-agent").CombinedOutput()
	if err != nil {
		t.Fatalf("helm template: %v: %s", err, out)
	}
	for probe, want := range map[string]string{"startupProbe": "/health", "livenessProbe": "/health", "readinessProbe": "/ready"} {
		m := regexp.MustCompile(probe + `:\s+httpGet:\s+path: (\S+)`).FindSubmatch(out)
		if m == nil || string(m[1]) != want {
			t.Errorf("%s path = %q, want %s", probe, m, want)
		}
	}
}
