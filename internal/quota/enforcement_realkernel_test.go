//go:build realkernel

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

package quota

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// Real-kernel check, run by hand on a host with quota filesystems mounted:
// NQA_ENFORCEMENT="xfs:/mnt/a:enforced,ext4:/mnt/b:off" (also: unknown)
// go test -tags realkernel -run RealKernel ./internal/quota/
// Build-tagged because gosec's taint analysis would otherwise trace the
// env-supplied path into the package's exec call.
func TestCheckEnforcement_RealKernel(t *testing.T) {
	spec := os.Getenv("NQA_ENFORCEMENT")
	if spec == "" {
		t.Skip("set NQA_ENFORCEMENT")
	}
	for _, entry := range strings.Split(spec, ",") {
		parts := strings.Split(entry, ":")
		if len(parts) != 3 {
			t.Fatalf("bad entry %q", entry)
		}
		err := CheckEnforcement(parts[0], parts[1])
		got := "enforced"
		switch {
		case errors.Is(err, ErrNotEnforced):
			got = "off"
		case err != nil:
			got = "unknown"
		}
		if got != parts[2] {
			t.Errorf("%s: got %s (%v)", entry, got, err)
		} else {
			t.Logf("%s: ok (%v)", entry, err)
		}
	}
}
