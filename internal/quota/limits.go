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
}

// GetXFSLimits is one XFS report read as a LimitReport. A mapping file that
// exists but cannot be read is an error.
func GetXFSLimits(basePath, projectsFile, projidFile string) (LimitReport, error) {
	return getLimits(basePath, projectsFile, projidFile, "xfs_quota", []string{"-x", "-c", "report -p -b", basePath},
		func(output []byte, names, ids map[string]string, unplaced func()) map[string]uint64 {
			limits, _ := parseXFSRows(output, names, ids, unplaced)
			return limits
		}, nil)
}

// GetExt4Limits is GetXFSLimits for ext4.
func GetExt4Limits(basePath, projectsFile, projidFile string) (LimitReport, error) {
	return getExt4Limits(basePath, projectsFile, projidFile, nil)
}

// GetExt4LimitsChecked is GetExt4Limits for callers that act on a path having
// no limit: output in which repquota states a failure is a *ToolError.
func GetExt4LimitsChecked(basePath, projectsFile, projidFile string) (LimitReport, error) {
	return getExt4Limits(basePath, projectsFile, projidFile, repquotaReportError)
}

func getExt4Limits(basePath, projectsFile, projidFile string, check func([]byte) error) (LimitReport, error) {
	return getLimits(basePath, projectsFile, projidFile, "repquota", []string{"-P", basePath},
		func(output []byte, names, ids map[string]string, unplaced func()) map[string]uint64 {
			limits, _ := parseExt4Rows(output, ids, names, unplaced)
			return limits
		}, check)
}

// GetExt4ProjectHardLimit returns the hard limit in bytes repquota reports for
// one project, found by "#id" or name, for callers with no path for it. listed
// is false when the report has no row for it. A failure repquota states, or a
// row of the project whose hard limit cannot be read, is an error: neither says
// there is no limit.
func GetExt4ProjectHardLimit(basePath, projectID, name string) (limit uint64, listed bool, err error) {
	if err := validateQuotaArg("basePath", basePath); err != nil {
		return 0, false, err
	}
	output, err := defaultRunner.Run("repquota", "-P", basePath)
	if err != nil {
		return 0, false, err
	}
	if err := repquotaReportError(output); err != nil {
		return 0, false, err
	}
	if err := unreadableExt4Row(output, projectID, name); err != nil {
		return 0, false, err
	}
	const key = "project"
	limits, used := parseExt4Rows(output, map[string]string{projectID: key}, map[string]string{name: key}, nil)
	_, listed = used[key]
	return limits[key], listed || limits[key] > 0, nil
}

// unreadableExt4Row fails on a row of the project, matched as parseExt4Rows
// matches it, that parseExt4Rows would pass over or read as having no limit.
func unreadableExt4Row(output []byte, projectID, name string) error {
	for _, line := range strings.Split(string(output), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if fields[0] != name {
			id, numbered := strings.CutPrefix(fields[0], "#")
			for _, flags := range []string{"--", "+-", "-+", "++"} {
				id = strings.TrimSuffix(id, flags)
			}
			if !numbered || id != projectID {
				continue
			}
		}
		if len(fields) >= 5 {
			if _, err := util.ParseSize(fields[4]); err == nil {
				continue
			}
		}
		// Quoted and cut short: the row is tool output.
		return fmt.Errorf("cannot read the hard limit of project %s from repquota row %s", projectID, strconv.Quote(fmt.Sprintf("%.200s", line)))
	}
	return nil
}

func getLimits(basePath, projectsFile, projidFile, command string, args []string,
	parse func(output []byte, names, ids map[string]string, unplaced func()) map[string]uint64,
	check func([]byte) error) (LimitReport, error) {
	if err := validateQuotaArg("basePath", basePath); err != nil {
		return LimitReport{}, err
	}
	output, err := defaultRunner.Run(command, args...)
	if err != nil {
		return LimitReport{}, err
	}
	if check != nil {
		if err := check(output); err != nil {
			return LimitReport{}, err
		}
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
	return LimitReport{ByPath: limits, Hidden: unplaced && (len(projectPaths) == 0 || len(projids) == 0)}, nil
}
