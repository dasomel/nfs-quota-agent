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

import "strings"

// ToolError is a failure a quota tool stated, or showed, in the output of a
// report command that exited 0.
type ToolError struct{ Line string }

func (e *ToolError) Error() string { return e.Line }

// GetXFSQuotaReportChecked is GetXFSQuotaReport for showing limits: output
// that carries xfs_quota's own error is a *ToolError, not a report without
// limits. Nothing that applies or verifies quotas uses it or the other checked
// reads.
func GetXFSQuotaReportChecked(basePath, projectsFile, projidFile string) (map[string]uint64, map[string]uint64, error) {
	return getXFSQuotaReport(basePath, projectsFile, projidFile, false, xfsReportError)
}

// GetExt4QuotaReportChecked is the same for repquota.
func GetExt4QuotaReportChecked(basePath, projectsFile, projidFile string) (map[string]uint64, map[string]uint64, error) {
	return getExt4QuotaReport(basePath, projectsFile, projidFile, false, repquotaReportError)
}

// xfsReportError finds the line xfs_quota perror()s when it may not query a
// quota (xfsprogs quota/report.c, get_dquot); it still exits 0. A missing
// quota (ENOENT, ENOSYS, ESRCH) prints nothing. Rows beside the line do not
// count: others may be missing.
//
// The marker is looked for anywhere in a line: stderr can land inside a row
// that stdout has only half flushed. No row can spoof it, as a project name
// holds no ':' (validateProjectName in validate.go; /etc/projid separates its
// fields with one).
func xfsReportError(output []byte) error {
	for _, line := range strings.Split(string(output), "\n") {
		if i := strings.Index(line, "XFS_GETQUOTA: "); i >= 0 {
			return &ToolError{strings.TrimSpace(line[i:])}
		}
	}
	return nil
}

// repquotaReportError finds the two ways repquota exits 0 without the project
// quotas (quota-tools quotaio_generic.c, repquota.c report_it). Scanning project
// by project it says "Cannot get quota for"; scanning through the kernel
// (Q_GETNEXTQUOTA, needs CAP_SYS_ADMIN) it says nothing and stops right after
// the header, where a completed report goes on to print blank lines.
func repquotaReportError(output []byte) error {
	if err := lineError(output, "repquota: Cannot get quota for "); err != nil {
		return err
	}
	s := string(output)
	if strings.Contains(s, "*** Report for project quotas") && strings.HasSuffix(s, "----------\n") {
		return &ToolError{"repquota stopped after the report header without listing any project (it may lack the privilege to query quotas)"}
	}
	return nil
}

func lineError(output []byte, prefix string) error {
	for _, line := range strings.Split(string(output), "\n") {
		if strings.HasPrefix(line, prefix) {
			return &ToolError{strings.TrimSpace(line)}
		}
	}
	return nil
}
