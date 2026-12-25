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
	"testing"
)

type outputRunner string

func (o outputRunner) Run(string, ...string) ([]byte, error) { return []byte(o), nil }

func TestCheckedReportsFailOnToolErrors(t *testing.T) {
	const header = "Project quota on /data (/dev/loop0)\n                               Blocks\nProject ID       Used       Soft       Hard    Warn/Grace\n---------- --------------------------------------------------\n"
	const extHeader = "*** Report for project quotas on device /dev/loop0\nBlock grace time: 7days; Inode grace time: 7days\n                        Block limits                File limits\nProject         used    soft    hard  grace    used  soft  hard  grace\n----------------------------------------------------------------------\n"
	for _, c := range []struct {
		name, output string
		ext4, fails  bool
	}{
		{"xfs denied only", "XFS_GETQUOTA: Operation not permitted\n", false, true},
		{"xfs denied with headers", header + "XFS_GETQUOTA: Operation not permitted\n", false, true},
		{"xfs rows and error", header + "#7 4 0 1024 00 [--------]\nXFS_GETQUOTA: Operation not permitted\n", false, true},
		{"xfs no rows", header, false, false},
		{"xfs nothing", "", false, false},
		{"xfs rows", header + "#7 4 0 1024 00 [--------]\n", false, false},
		{"ext4 per project denied", extHeader + "repquota: Cannot get quota for project 7 from kernel on /dev/loop0: Operation not permitted\n\n\n", true, true},
		{"ext4 silent stop", extHeader, true, true},
		{"ext4 completed, no rows", extHeader + "\n\n", true, false},
		{"ext4 rows", extHeader + "#7 -- 4 0 1024 1 0 0\n\n\n", true, false},
		{"ext4 unrelated warning", "repquota: Cannot stat() mounted device /dev/root: No such file or directory\n" + extHeader + "#7 -- 4 0 1024 1 0 0\n\n\n", true, false},
		{"ext4 nothing", "", true, false},
	} {
		restore := SetCommandRunnerForTesting(outputRunner(c.output))
		checked, plain := GetXFSQuotaReportChecked, GetXFSQuotaReport
		if c.ext4 {
			checked, plain = GetExt4QuotaReportChecked, GetExt4QuotaReport
		}
		_, _, err := checked("/data", "/none/projects", "/none/projid")
		_, _, plainErr := plain("/data", "/none/projects", "/none/projid")
		restore()
		var toolErr *ToolError
		if errors.As(err, &toolErr) != c.fails || (err != nil) != c.fails {
			t.Errorf("%s: err = %v, want failure %v", c.name, err, c.fails)
		}
		// Apply-side callers of the unchecked report see no change.
		if plainErr != nil {
			t.Errorf("%s: unchecked report err = %v", c.name, plainErr)
		}
	}
}

func TestCheckedReportsValidateThePath(t *testing.T) {
	defer SetCommandRunnerForTesting(outputRunner(""))()
	for _, report := range []func(string, string, string) (map[string]uint64, map[string]uint64, error){GetXFSQuotaReportChecked, GetExt4QuotaReportChecked} {
		if _, _, err := report("/data/proj ect", "/none", "/none"); err == nil {
			t.Error("invalid path accepted")
		}
	}
}
