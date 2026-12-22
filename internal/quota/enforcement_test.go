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
	"slices"
	"testing"
)

// Captured from xfs_quota 6.6.0 on kernel 6.8.0.
func projectState(accounting, enforcement string) string {
	return "Project quota state on /data (/dev/loop0)\n  Accounting: " + accounting +
		"\n  Enforcement: " + enforcement + "\n  Inode: #131 (2 blocks, 2 extents)\nBlocks grace time: [7 days]\n"
}

func TestCheckEnforcement(t *testing.T) {
	const enforced, off, unknown = "enforced", "off", "unknown"
	tests := []struct {
		name   string
		fsType string
		output string
		err    error
		want   string
	}{
		{"xfs on", FSTypeXFS, projectState("ON", "ON"), nil, enforced},
		{"ext4 on", FSTypeExt4, projectState("ON", "ON"), nil, enforced},
		{"xfs accounting only", FSTypeXFS, projectState("ON", "OFF"), nil, off},
		{"ext4 accounting only", FSTypeExt4, projectState("ON", "OFF"), nil, off},
		{"user quota only", FSTypeXFS, projectState("OFF", "OFF"), nil, off},
		{"no quota at all", FSTypeXFS, "", nil, off},
		// xfs_quota exits 0 for a path it cannot use.
		{"not a mount point", FSTypeXFS, "xfs_quota: cannot setup path for mount /data: No such device or address\n", nil, unknown},
		{"truncated block", FSTypeXFS, "Project quota state on /data (/dev/loop0)\n", nil, unknown},
		{"command missing", FSTypeExt4, "", errors.New("executable file not found"), unknown},
		{"btrfs enabled", FSTypeBtrfs, "Qgroupid Referenced Exclusive Path\n0/5 16.00KiB 16.00KiB <toplevel>\n", nil, enforced},
		{"btrfs disabled", FSTypeBtrfs, "ERROR: can't list qgroups: quotas not enabled\n", errors.New("exit status 1"), off},
		{"btrfs other failure", FSTypeBtrfs, "ERROR: not a btrfs filesystem: /data\n", errors.New("exit status 1"), unknown},
		{"unsupported fs", "nfs", "", nil, unknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := &fakeRunner{fn: func(string, ...string) ([]byte, error) { return []byte(tc.output), tc.err }}
			withFakeRunner(t, r)

			err := CheckEnforcement(tc.fsType, "/data")
			got := enforced
			switch {
			case errors.Is(err, ErrNotEnforced):
				got = off
			case err != nil:
				got = unknown
			}
			if got != tc.want {
				t.Fatalf("got %s (%v), want %s", got, err, tc.want)
			}
		})
	}
}

func TestCheckEnforcement_Commands(t *testing.T) {
	for fsType, want := range map[string][]string{
		FSTypeXFS:   {"xfs_quota", "-x", "-f", "-c", "state -p", "/data"},
		FSTypeExt4:  {"xfs_quota", "-x", "-f", "-c", "state -p", "/data"},
		FSTypeBtrfs: {"btrfs", "qgroup", "show", "/data"},
	} {
		r := &fakeRunner{}
		withFakeRunner(t, r)
		_ = CheckEnforcement(fsType, "/data")
		if len(r.calls) != 1 || !slices.Equal(append([]string{r.calls[0].name}, r.calls[0].args...), want) {
			t.Errorf("%s: calls = %+v, want %v", fsType, r.calls, want)
		}
	}
}

func TestCheckEnforcement_InvalidPathRunsNothing(t *testing.T) {
	r := &fakeRunner{}
	withFakeRunner(t, r)
	err := CheckEnforcement(FSTypeXFS, "/data proj")
	if err == nil || errors.Is(err, ErrNotEnforced) || len(r.calls) != 0 {
		t.Fatalf("err = %v, calls = %+v", err, r.calls)
	}
}
