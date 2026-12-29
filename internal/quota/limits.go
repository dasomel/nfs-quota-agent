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
	"io/fs"
	"slices"
	"strconv"
	"strings"

	"github.com/dasomel/nfs-quota-agent/internal/util"
)

// LimitReport is the filesystem's hard limits by path, for callers that must
// know whether a path has none.
type LimitReport struct {
	ByPath map[string]uint64
	// Hidden means a limit exists that the report could not place while a
	// mapping file is missing or empty, so it may belong to any path absent
	// from ByPath. With both mappings populated, unplaced limits are taken to
	// be leftovers of deleted projects, which XFS keeps listing.
	Hidden bool
	// IDs are the project IDs the projects file gave each path, sorted, in the
	// read that placed the rows: a later read may answer differently.
	IDs map[string][]uint32
}

// GetXFSLimits is one XFS report read as a LimitReport. A mapping file that
// exists but cannot be read is an error.
func GetXFSLimits(basePath, projectsFile, projidFile string) (LimitReport, error) {
	return getLimits(basePath, projectsFile, projidFile, "xfs_quota", []string{"-x", "-c", "report -p -b", basePath},
		func(output []byte, names, ids map[string]string, unplaced func()) map[string]uint64 {
			limits, _ := parseXFSRows(output, names, ids, unplaced)
			return limits
		})
}

// GetExt4Limits is GetXFSLimits for ext4.
func GetExt4Limits(basePath, projectsFile, projidFile string) (LimitReport, error) {
	return getLimits(basePath, projectsFile, projidFile, "repquota", []string{"-P", basePath},
		func(output []byte, names, ids map[string]string, unplaced func()) map[string]uint64 {
			limits, _ := parseExt4Rows(output, ids, names, unplaced)
			return limits
		})
}

// GetExt4ProjectHardLimit returns the hard limit in bytes of one project, for
// callers that act on it having none. repquota runs with -v, without which it
// omits a project that uses nothing although a limit is set, and with -n, so
// every row is "#<id>" and the host's /etc/projid plays no part. listed is
// false when the report has no row for the ID: it then has no limit and no
// usage. A failure repquota states, a report that stops before its end, or a
// row of the project whose hard limit cannot be read, is an error: none says
// there is no limit.
func GetExt4ProjectHardLimit(basePath, projectID string) (limit uint64, listed bool, err error) {
	_, limit, _, listed, err = getExt4ProjectReport(basePath, projectID)
	return limit, listed, err
}

// GetExt4ProjectReport is GetExt4ProjectHardLimit that also returns the bytes
// the same report shows as used, 0 if it does not list the project. A usage
// that cannot be read is an error too.
func GetExt4ProjectReport(basePath, projectID string) (limit, used uint64, listed bool, err error) {
	output, limit, used, listed, err := getExt4ProjectReport(basePath, projectID)
	if err == nil {
		err = unreadableColumn(output, projectID, "repquota", "usage", 2)
	}
	if err != nil {
		return 0, 0, false, err
	}
	return limit, used, listed, nil
}

func getExt4ProjectReport(basePath, projectID string) (output []byte, limit, used uint64, listed bool, err error) {
	if err := validateQuotaArg("basePath", basePath); err != nil {
		return nil, 0, 0, false, err
	}
	output, err = defaultRunner.Run("repquota", "-P", "-n", "-v", basePath)
	if err != nil {
		return nil, 0, 0, false, err
	}
	if err := repquotaReportError(output); err != nil {
		return nil, 0, 0, false, err
	}
	// With -n rows are printed as they are read, and a scan the kernel fails
	// part-way still exits 0 without a message; only a completed report goes on
	// to print blank lines.
	if !strings.HasSuffix(string(output), "\n\n") {
		return nil, 0, 0, false, &ToolError{"repquota stopped before the end of the report"}
	}
	if err := unreadableColumn(output, projectID, "repquota", "hard limit", 4); err != nil {
		return nil, 0, 0, false, err
	}
	const key = "project"
	limits, usage := parseExt4Rows(output, map[string]string{projectID: key}, nil, nil)
	used, listed = usage[key]
	return output, limits[key], used, listed || limits[key] > 0, nil
}

// unreadableColumn fails on a "#<id>" row of the project, matched as
// parseExt4Rows and parseXFSRows match it, whose column of a size they would
// pass over or read as 0.
func unreadableColumn(output []byte, projectID, command, what string, column int) error {
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		id, numbered := strings.CutPrefix(fields[0], "#")
		for _, flags := range []string{"--", "+-", "-+", "++"} {
			id = strings.TrimSuffix(id, flags)
		}
		if !numbered || id != projectID {
			continue
		}
		if len(fields) > column {
			if _, err := util.ParseSize(fields[column]); err == nil {
				continue
			}
		}
		// Quoted and cut short: the row is tool output.
		return fmt.Errorf("cannot read the %s of project %s from %s row %s", what, projectID, command, strconv.Quote(fmt.Sprintf("%.200s", line)))
	}
	return nil
}

func getLimits(basePath, projectsFile, projidFile, command string, args []string,
	parse func(output []byte, names, ids map[string]string, unplaced func()) map[string]uint64) (LimitReport, error) {
	if err := validateQuotaArg("basePath", basePath); err != nil {
		return LimitReport{}, err
	}
	output, err := defaultRunner.Run(command, args...)
	if err != nil {
		return LimitReport{}, err
	}
	projectPaths, err := readColonMapping(projectsFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return LimitReport{}, fmt.Errorf("read projects file %q: %w", projectsFile, err)
	}
	projids, err := readColonMapping(projidFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return LimitReport{}, fmt.Errorf("read projid file %q: %w", projidFile, err)
	}

	unplaced := false
	limits := parse(output, joinNameToPaths(projids, projectPaths), projectPaths, func() { unplaced = true })
	pathIDs := make(map[string][]uint32)
	for id, path := range projectPaths {
		if n, err := strconv.ParseUint(id, 10, 32); err == nil {
			pathIDs[path] = append(pathIDs[path], uint32(n))
		}
	}
	for _, list := range pathIDs {
		slices.Sort(list)
	}
	return LimitReport{ByPath: limits, Hidden: unplaced && (len(projectPaths) == 0 || len(projids) == 0), IDs: pathIDs}, nil
}
