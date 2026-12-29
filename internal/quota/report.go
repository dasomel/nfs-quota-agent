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
	"math"
	"strconv"
	"strings"

	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// ExpectedEnforcedBytes returns the on-disk hard limit the kernel holds after
// ApplyXFSQuota/ApplyExt4Quota/ApplyBtrfsQuota ask for sizeBytes, given fsType
// -- not necessarily sizeBytes itself. XFS and ext4 are both given whole KiB
// (`bhard=%dk` / setquota's KB hard limit column): sizeBytes rounded down, 1
// KiB at least. XFS stores the limit in filesystem blocks and rounds that up
// (xfs_qm_scall_setqlim, XFS_B_TO_FSB), so it needs blockSize, from BlockSize;
// the others ignore it. For XFS blockSize must be positive, as BlockSize's is.
// A result past MaxInt64 is MaxInt64, which no report matches.
// btrfs qgroup limits are raw bytes. A caller verifying
// on-disk state must compare against this, not the requested sizeBytes (#10,
// #374).
func ExpectedEnforcedBytes(fsType string, sizeBytes, blockSize int64) int64 {
	switch fsType {
	case FSTypeXFS, FSTypeExt4:
		sizeKB := sizeBytes / 1024
		if sizeKB == 0 {
			sizeKB = 1
		}
		enforced := sizeKB * 1024
		if fsType == FSTypeXFS {
			if rest := enforced % blockSize; rest != 0 {
				enforced += min(blockSize-rest, math.MaxInt64-enforced)
			}
		}
		return enforced
	default:
		return sizeBytes
	}
}

// GetXFSQuotaReport parses xfs_quota report. projectsFile and projidFile
// are read directly (not through defaultRunner) to resolve project
// name/ID to filesystem path -- callers must pass the same paths the
// agent applies quotas against (a.projectsFile/a.projidFile), not assume
// the standard /etc/projects and /etc/projid; a caller with no
// configurable paths of its own (e.g. the status/UI reporting path) can
// pass those two literals directly.
func GetXFSQuotaReport(basePath, projectsFile, projidFile string) (map[string]uint64, map[string]uint64, error) {
	return getXFSQuotaReport(basePath, projectsFile, projidFile, false, nil)
}

// GetXFSQuotaReportStrict is GetXFSQuotaReport for callers that cannot
// safely treat an unreadable project mapping as an empty quota report. It
// returns errors from both configured mapping files after the report command
// succeeds; the non-strict function keeps its best-effort reporting behavior.
func GetXFSQuotaReportStrict(basePath, projectsFile, projidFile string) (map[string]uint64, map[string]uint64, error) {
	return getXFSQuotaReport(basePath, projectsFile, projidFile, true, nil)
}

// readColonMapping reads a "key:value" colon-separated mapping file (the
// on-disk format of both /etc/projects and /etc/projid) into key -> value,
// skipping blank lines and lines starting with "#"; a line with no ':' is
// ignored, and when a key repeats the last line wins. On a read error it
// returns an empty map alongside the error: a best-effort (non-strict)
// caller drops the error and carries on with no mappings, while a strict
// caller surfaces it.
//
// This deliberately doesn't reuse project.go's ReadProjectsFile/
// ReadProjidFile: those two swallow os.IsNotExist (a missing file reads as
// an empty map with a nil error), whereas the *Strict report functions
// below must treat a missing mapping file as an error, not as "no
// projects". ReadProjidFile also inverts its result to id -> name, while
// every caller here wants the on-disk name -> id / id -> path direction as
// written.
func readColonMapping(path string) (map[string]string, error) {
	colonMap, _, err := loadMapping(path)
	if err != nil {
		return make(map[string]string), err
	}
	return colonMap, nil
}

// joinNameToPaths builds a projectName -> path mapping by joining projidMap
// (name -> id) with projectPaths (id -> path); a name whose id has no entry
// in projectPaths is omitted.
func joinNameToPaths(projidMap, projectPaths map[string]string) map[string]string {
	nameToPaths := make(map[string]string)
	for name, id := range projidMap {
		if path, ok := projectPaths[id]; ok {
			nameToPaths[name] = path
		}
	}
	return nameToPaths
}

func getXFSQuotaReport(basePath, projectsFile, projidFile string, strict bool, check func([]byte) error) (map[string]uint64, map[string]uint64, error) {
	if err := validateQuotaArg("basePath", basePath); err != nil {
		return nil, nil, err
	}

	quotaMap := make(map[string]uint64)
	usageMap := make(map[string]uint64)

	output, err := defaultRunner.Run("xfs_quota", "-x", "-c", "report -p -b", basePath)
	if err != nil {
		return quotaMap, usageMap, err
	}
	if check != nil {
		if err := check(output); err != nil {
			return quotaMap, usageMap, err
		}
	}

	// Parse projid file to get projectName -> projectID mapping
	projidMap, err := readColonMapping(projidFile)
	if err != nil && strict {
		return quotaMap, usageMap, fmt.Errorf("read projid file %q: %w", projidFile, err)
	}

	// Parse projects file to get projectID -> path mapping
	projectPaths, err := readColonMapping(projectsFile)
	if err != nil && strict {
		return quotaMap, usageMap, fmt.Errorf("read projects file %q: %w", projectsFile, err)
	}

	// Build projectName -> path mapping
	nameToPaths := joinNameToPaths(projidMap, projectPaths)

	quotaMap, usageMap = parseXFSQuotaReportOutput(output, nameToPaths, projectPaths)
	return quotaMap, usageMap, nil
}

// parseXFSQuotaReportOutput parses `xfs_quota -x -c "report -p -b"`'s stdout
// into (quotaMap, usageMap) keyed by filesystem path, resolving each row's
// project name or ID against nameToPaths/projectPaths (built from
// projid/projects file content by GetXFSQuotaReport). Pure function, no
// I/O -- split out so it can be fuzzed directly against arbitrary tool
// output (#7), the same treatment PR #65 already gave
// parseBtrfsQgroupShow.
func parseXFSQuotaReportOutput(output []byte, nameToPaths, projectPaths map[string]string) (quotaMap, usageMap map[string]uint64) {
	return parseXFSRows(output, nameToPaths, projectPaths, nil)
}

// parseXFSRows is parseXFSQuotaReportOutput that also calls unplaced, if not
// nil, for each row with a hard limit that resolves to no path.
func parseXFSRows(output []byte, nameToPaths, projectPaths map[string]string, unplaced func()) (quotaMap, usageMap map[string]uint64) {
	quotaMap = make(map[string]uint64)
	usageMap = make(map[string]uint64)

	lines := strings.Split(string(output), "\n")
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}

		// Skip header lines
		if fields[0] == "Project" || strings.HasPrefix(fields[0], "-") {
			continue
		}

		projectName := strings.TrimPrefix(fields[0], "#")
		// Try to find path by project name first, then by project ID
		var path string
		if p, ok := nameToPaths[projectName]; ok {
			path = p
		} else if p, ok := projectPaths[projectName]; ok {
			path = p
		} else {
			if _, ok, err := parseXFSBlockHardLimit(fields); unplaced != nil && err == nil && ok {
				unplaced()
			}
			continue
		}

		// Used is in KB, convert to bytes
		if used, err := util.ParseSize(fields[1]); err == nil {
			usageMap[path] = used * 1024
		}
		// Hard limit is in KB
		if hardBytes, ok, err := parseXFSBlockHardLimit(fields); err == nil && ok {
			quotaMap[path] = hardBytes
		}
	}

	return quotaMap, usageMap
}

// parseXFSBlockHardLimit parses the block hard limit column (fields[3]) in KB
// and converts to bytes.
// Returns (bytes, true, nil) if hard limit is parsed and > 0.
// Returns (0, false, nil) if hard limit is 0 (no quota limit set).
// Returns an error if fields has fewer than 4 columns or ParseSize fails.
func parseXFSBlockHardLimit(fields []string) (uint64, bool, error) {
	if len(fields) < 4 {
		return 0, false, errors.New("fewer than 4 columns")
	}
	hardKB, err := util.ParseSize(fields[3])
	if err != nil {
		return 0, false, err
	}
	if hardKB == 0 {
		return 0, false, nil
	}
	return hardKB * 1024, true, nil
}

// GetXFSProjectHardLimit reads back the on-disk block hard limit in bytes for a
// single XFS project using xfs_quota's -n (numeric ID) and -L/-U (project ID range)
// filters. It avoids reading or parsing the full filesystem report and
// projects/projid mapping files on every apply.
//
// Returns (hardLimitBytes, true, nil) if the project quota was found and > 0.
// Returns (0, false, nil) if the project has no quota record on disk.
func GetXFSProjectHardLimit(basePath string, projectID uint32) (uint64, bool, error) {
	hard, _, found, err := GetXFSProjectReport(basePath, projectID)
	return hard, found, err
}

// GetXFSProjectReport is GetXFSProjectHardLimit that also returns the bytes
// the same report shows as used, 0 if it does not say.
func GetXFSProjectReport(basePath string, projectID uint32) (hard, used uint64, found bool, err error) {
	_, hard, used, found, err = getXFSProjectReport(basePath, projectID, nil)
	return hard, used, found, err
}

// GetXFSProjectHardLimitChecked is GetXFSProjectHardLimit for callers that act
// on the project having no limit: output carrying xfs_quota's own error is a
// *ToolError.
func GetXFSProjectHardLimitChecked(basePath string, projectID uint32) (uint64, bool, error) {
	_, hard, _, found, err := getXFSProjectReport(basePath, projectID, xfsReportError)
	return hard, found, err
}

// GetXFSProjectReportChecked is GetXFSProjectHardLimitChecked that also returns
// the bytes used. A usage that cannot be read is an error too.
func GetXFSProjectReportChecked(basePath string, projectID uint32) (hard, used uint64, found bool, err error) {
	output, hard, used, found, err := getXFSProjectReport(basePath, projectID, xfsReportError)
	if err == nil {
		err = unreadableColumn(output, strconv.FormatUint(uint64(projectID), 10), "xfs_quota", "usage", 1)
	}
	if err != nil {
		return 0, 0, false, err
	}
	return hard, used, found, nil
}

func getXFSProjectReport(basePath string, projectID uint32, check func([]byte) error) (output []byte, hard, used uint64, found bool, err error) {
	if err := validateQuotaArg("basePath", basePath); err != nil {
		return nil, 0, 0, false, err
	}
	idStr := strconv.FormatUint(uint64(projectID), 10)
	cmd := fmt.Sprintf("report -p -b -n -L %s -U %s", idStr, idStr)
	output, err = defaultRunner.Run("xfs_quota", "-x", "-c", cmd, basePath)
	if err != nil {
		return nil, 0, 0, false, err
	}
	if check != nil {
		if err := check(output); err != nil {
			return nil, 0, 0, false, err
		}
	}
	hard, found, err = parseXFSProjectHardLimitOutput(output, projectID)
	_, usage := parseXFSRows(output, nil, map[string]string{idStr: idStr}, nil)
	return output, hard, usage[idStr], found, err
}

// parseXFSProjectHardLimitOutput parses `xfs_quota -x -c "report -p -b -n -L <id> -U <id>"`
// output for a specific numeric project ID (#<id>), reusing parseXFSBlockHardLimit for
// column parsing and KB-to-byte conversion.
func parseXFSProjectHardLimitOutput(output []byte, projectID uint32) (uint64, bool, error) {
	expectedPrefix := "#" + strconv.FormatUint(uint64(projectID), 10)
	lines := strings.Split(string(output), "\n")
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		// Skip header lines
		if fields[0] == "Project" || strings.HasPrefix(fields[0], "-") {
			continue
		}
		if fields[0] != expectedPrefix {
			continue
		}
		hardBytes, ok, err := parseXFSBlockHardLimit(fields)
		if err != nil {
			return 0, false, fmt.Errorf("failed to parse xfs_quota hard limit for project %d from line %q: %w", projectID, line, err)
		}
		return hardBytes, ok, nil
	}
	return 0, false, nil
}

// GetExt4QuotaReport parses repquota output. projectsFile and projidFile
// are read directly (not basePath) to resolve each row to a filesystem
// path -- see GetXFSQuotaReport's doc comment for why callers must pass
// the agent's configured paths rather than assume /etc/projects/
// /etc/projid.
//
// projidFile matters here in a way it didn't before PR #155: real
// `repquota -P` prints a row's *name* column (resolved via /etc/projid),
// not "#<id>", whenever that project ID has a name registered -- and
// AddProject always registers one for every quota this agent applies. So
// in practice every real row for an agent-managed path is name-keyed, not
// "#<id>"-keyed. Confirmed against real `repquota -P` output on ext4
// (mkfs.ext4 -O project,quota, mount -o prjquota) on a real kernel (colima
// VM, aarch64 Ubuntu 24.04 -- the same environment AGENTS.md's ext4
// kernel-module gotcha used): applying a project quota by name "pv-e2e"
// and then running `repquota -P` printed the row as
// "pv-e2e    --       4       0  102400 ...", never "#<id>". The prior
// version of this function only recognized "#<id>" rows, so it silently
// dropped every row an agent apply actually produces -- read-back
// verification (agent.go's verifyQuotaOnDisk) failed unconditionally for
// every ext4 PV, 100% reproducibly, which is exactly what PR #155's
// Air-Gap E2E ext4 job hit.
func GetExt4QuotaReport(basePath, projectsFile, projidFile string) (map[string]uint64, map[string]uint64, error) {
	return getExt4QuotaReport(basePath, projectsFile, projidFile, false, nil)
}

// GetExt4QuotaReportStrict is GetExt4QuotaReport for callers that cannot
// safely treat an unreadable project mapping as an empty quota report. The
// non-strict function keeps its best-effort reporting behavior.
func GetExt4QuotaReportStrict(basePath, projectsFile, projidFile string) (map[string]uint64, map[string]uint64, error) {
	return getExt4QuotaReport(basePath, projectsFile, projidFile, true, nil)
}

func getExt4QuotaReport(basePath, projectsFile, projidFile string, strict bool, check func([]byte) error) (map[string]uint64, map[string]uint64, error) {
	if err := validateQuotaArg("basePath", basePath); err != nil {
		return nil, nil, err
	}

	quotaMap := make(map[string]uint64)
	usageMap := make(map[string]uint64)

	output, err := defaultRunner.Run("repquota", "-P", basePath)
	if err != nil {
		return quotaMap, usageMap, err
	}
	if check != nil {
		if err := check(output); err != nil {
			return quotaMap, usageMap, err
		}
	}

	// Parse projects file (use projectsFile, not basePath): projectID -> path
	projectPaths, err := readColonMapping(projectsFile)
	if err != nil && strict {
		return quotaMap, usageMap, fmt.Errorf("read projects file %q: %w", projectsFile, err)
	}

	// Parse projid file: projectName -> projectID -- needed to resolve the
	// name-keyed rows real repquota -P actually emits (see doc comment
	// above).
	projidMap, err := readColonMapping(projidFile)
	if err != nil && strict {
		return quotaMap, usageMap, fmt.Errorf("read projid file %q: %w", projidFile, err)
	}

	// Build projectName -> path mapping.
	//
	// Hazard: this map is built from the agent's *configured* projidFile
	// (a.projidFile), but the names repquota -P actually prints in output
	// are resolved by the repquota binary itself against whatever it reads
	// as /etc/projid on the host it runs on. Under a non-default
	// --projid-file, those two can disagree -- a name repquota resolved
	// from the real /etc/projid may not be a key in this map at all
	// (dropped row, read-back looks like a permanent failure), or may
	// coincidentally collide with an unrelated name this map does have
	// (silent match against the wrong path). This is the same hazard
	// AGENTS.md documents for GetExt4QuotaReport's name-keyed row
	// resolution; not fixed here.
	nameToPaths := joinNameToPaths(projidMap, projectPaths)

	quotaMap, usageMap = parseExt4RepquotaOutput(output, projectPaths, nameToPaths)
	return quotaMap, usageMap, nil
}

// parseExt4RepquotaOutput parses `repquota -P`'s stdout into
// (quotaMap, usageMap) keyed by filesystem path, resolving each row
// against projectPaths (id -> path) when the row is "#<id>"-keyed, or
// nameToPaths (name -> path, built from projid+projects content by
// GetExt4QuotaReport) when it's name-keyed -- see GetExt4QuotaReport's doc
// comment for why the name-keyed case is the one real repquota -P output
// actually produces for an agent-managed project. Pure function, no I/O --
// split out so it can be fuzzed directly against arbitrary tool output
// (#7), the same treatment PR #65 already gave parseBtrfsQgroupShow.
func parseExt4RepquotaOutput(output []byte, projectPaths, nameToPaths map[string]string) (quotaMap, usageMap map[string]uint64) {
	return parseExt4Rows(output, projectPaths, nameToPaths, nil)
}

// parseExt4Rows is parseExt4RepquotaOutput that also calls unplaced, if not
// nil, for each row with a hard limit that resolves to no path.
func parseExt4Rows(output []byte, projectPaths, nameToPaths map[string]string, unplaced func()) (quotaMap, usageMap map[string]uint64) {
	quotaMap = make(map[string]uint64)
	usageMap = make(map[string]uint64)

	lines := strings.Split(string(output), "\n")
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}

		// Skip header/separator lines. Real repquota -P project rows
		// themselves start with either "#<id>" (e.g. "#0        -- ...",
		// used when the ID has no /etc/projid name) or the project's name
		// (e.g. "pv-e2e    --       4 ..."), so a bare HasPrefix(line, "#")
		// here would drop every "#<id>" data row along with the header --
		// checked and fixed as part of #10.
		if fields[0] == "Project" || strings.HasPrefix(line, "-") {
			continue
		}

		var path string
		if strings.HasPrefix(fields[0], "#") {
			projectID := strings.TrimPrefix(fields[0], "#")
			projectID = strings.TrimSuffix(projectID, "--")
			projectID = strings.TrimSuffix(projectID, "+-")
			projectID = strings.TrimSuffix(projectID, "-+")
			projectID = strings.TrimSuffix(projectID, "++")

			// Make the "this column must be a numeric project ID" assumption
			// explicit instead of relying entirely on an accidental
			// map-lookup miss to reject anything that isn't (unverified
			// against every real repquota banner variant; this guard is the
			// cheap insurance).
			if _, err := strconv.ParseUint(projectID, 10, 32); err != nil {
				continue
			}
			p, ok := projectPaths[projectID]
			if !ok {
				reportUnplaced(fields, unplaced)
				continue
			}
			path = p
		} else {
			// Real repquota -P prints the project's /etc/projid name here
			// instead of "#<id>" whenever one is registered -- which
			// AddProject always does for a quota this agent applied. See
			// GetExt4QuotaReport's doc comment for the real-kernel evidence.
			p, ok := nameToPaths[fields[0]]
			if !ok {
				reportUnplaced(fields, unplaced)
				continue
			}
			path = p
		}

		// Used is in KB
		if used, err := util.ParseSize(fields[2]); err == nil {
			usageMap[path] = used * 1024
		}
		// Hard limit
		if hard, err := util.ParseSize(fields[4]); err == nil && hard > 0 {
			quotaMap[path] = hard * 1024
		}
	}

	return quotaMap, usageMap
}

// reportUnplaced calls unplaced for a repquota row that has a hard limit.
func reportUnplaced(fields []string, unplaced func()) {
	if hard, err := util.ParseSize(fields[4]); unplaced != nil && err == nil && hard > 0 {
		unplaced()
	}
}
