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
	"fmt"
	"strings"
)

// ErrNotEnforced means the kernel does not enforce project limits, even where
// setting and reading back a limit succeeds.
var ErrNotEnforced = errors.New("project quota limits are not enforced")

// CheckEnforcement returns nil when the kernel enforces limits at path, an
// error wrapping ErrNotEnforced when it does not, and any other error when
// that could not be determined. Mount options are not consulted: they stay
// stale across quotaon/quotaoff.
func CheckEnforcement(fsType, path string) error {
	if err := validateQuotaArg("path", path); err != nil {
		return err
	}
	switch fsType {
	case FSTypeXFS, FSTypeExt4:
		output, err := defaultRunner.Run("xfs_quota", "-x", "-f", "-c", "state -p", path)
		if err != nil {
			return fmt.Errorf("failed to read project quota state: %w, output: %s", err, output)
		}
		// No quota of any kind prints nothing.
		if strings.TrimSpace(string(output)) == "" {
			return fmt.Errorf("%w: no project quota state reported", ErrNotEnforced)
		}
		// xfs_quota exits 0 on errors too, so anything unrecognized is unknown.
		_, block, found := strings.Cut(string(output), "Project quota state on ")
		if found {
			for _, line := range strings.Split(block, "\n") {
				switch strings.TrimSpace(line) {
				case "Enforcement: ON":
					return nil
				case "Enforcement: OFF":
					return fmt.Errorf("%w: project quota state reports Enforcement: OFF", ErrNotEnforced)
				}
			}
		}
		return fmt.Errorf("unrecognized project quota state output: %s", output)
	case FSTypeBtrfs:
		output, err := defaultRunner.Run("btrfs", "qgroup", "show", path)
		if err != nil {
			if strings.Contains(string(output), "quotas not enabled") {
				return fmt.Errorf("%w: btrfs quotas not enabled; run 'btrfs quota enable %s'", ErrNotEnforced, path)
			}
			return fmt.Errorf("failed to read btrfs quota state: %w, output: %s", err, output)
		}
		return nil
	default:
		return fmt.Errorf("unsupported filesystem type: %s", fsType)
	}
}
