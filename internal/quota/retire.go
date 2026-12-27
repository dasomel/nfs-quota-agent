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
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// ProjectClaim is every mapping entry standing in the way of one (path, name,
// ID): the stale IDs and all the names and paths recorded for them.
type ProjectClaim struct {
	IDs, Names, Paths []string
	NameOf            map[string]string // stale ID to its one name
}

type mappingLine struct {
	raw, key, value string
}

func readMappingLines(filename, marker string) ([]mappingLine, error) {
	data, err := os.ReadFile(filepath.Clean(filename))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var lines []mappingLine
	for _, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(line, ":")
		if !found {
			// appendToFile refuses over a bare marker; removing other lines
			// would not help.
			if line == marker {
				return nil, fmt.Errorf("%s: unfinished entry %q", filename, line)
			}
			continue
		}
		lines = append(lines, mappingLine{raw: raw, key: key, value: value})
	}
	return lines, nil
}

// ConflictingProjects returns what AddProject(path, projectName, projectID)
// trips over, read from the files themselves. It errs on anything it cannot
// account for completely, so that RetireProjects never acts on a guess.
func ConflictingProjects(path, projectName string, projectID uint32, projectsFile, projidFile string) (ProjectClaim, error) {
	idStr := strconv.FormatUint(uint64(projectID), 10)
	projids, err := readMappingLines(projidFile, projectName) // name:id
	if err != nil {
		return ProjectClaim{}, err
	}
	projects, err := readMappingLines(projectsFile, idStr) // id:path
	if err != nil {
		return ProjectClaim{}, err
	}

	claim := ProjectClaim{NameOf: map[string]string{}}
	add := func(list *[]string, value string) {
		if !slices.Contains(*list, value) {
			*list = append(*list, value)
		}
	}
	for _, l := range projids {
		if (l.key == projectName) != (l.value == idStr) {
			add(&claim.IDs, l.value)
		}
	}
	for _, l := range projects {
		if (l.key == idStr) != (l.value == path) {
			add(&claim.IDs, l.key)
		}
	}
	if len(claim.IDs) == 0 {
		return ProjectClaim{}, errors.New("no mapping entry explains the conflict")
	}
	for _, id := range claim.IDs {
		if n, err := strconv.ParseUint(id, 10, 32); err != nil || n == 0 {
			return ProjectClaim{}, fmt.Errorf("unusable project id %q", id)
		}
	}

	// removeLineFromFile matches "key:" at the start of the raw line.
	removable := func(l mappingLine) error {
		if l.key == "" || l.value == "" || !strings.HasPrefix(l.raw, l.key+":") {
			return fmt.Errorf("unusable mapping line %q", l.raw)
		}
		return nil
	}
	for _, l := range projids {
		if slices.Contains(claim.IDs, l.value) {
			if err := removable(l); err != nil {
				return ProjectClaim{}, err
			}
			add(&claim.Names, l.key)
		}
	}
	for _, l := range projids {
		if slices.Contains(claim.Names, l.key) && !slices.Contains(claim.IDs, l.value) {
			return ProjectClaim{}, fmt.Errorf("project name %q is also mapped to id %s", l.key, l.value)
		}
	}
	for _, l := range projects {
		if slices.Contains(claim.IDs, l.key) {
			if err := removable(l); err != nil {
				return ProjectClaim{}, err
			}
			add(&claim.Paths, l.value)
		}
	}
	// The files are shared with administrators, whose projects no PV list can
	// show to be in use, and RetireProjects drops every line of an ID.
	for _, id := range claim.IDs {
		var names, paths []string
		for _, l := range projids {
			if l.value == id {
				add(&names, l.key)
			}
		}
		for _, l := range projects {
			if l.key == id {
				add(&paths, l.value)
			}
		}
		switch {
		case len(paths) > 1:
			return ProjectClaim{}, fmt.Errorf("project id %s has more than one path %v", id, paths)
		case len(names) > 1:
			return ProjectClaim{}, fmt.Errorf("project id %s has more than one name %v", id, names)
		case len(names) == 0:
			// Never left by this agent: AddProject writes projid first, and
			// orphan removal and RetireProjects remove projects first.
			return ProjectClaim{}, fmt.Errorf("project id %s has a path and no name", id)
		}
		claim.NameOf[id] = names[0]
	}
	return claim, nil
}

// RetireProjects removes claim's entries. projects goes first: interrupted
// after it, only a name line is left, which blocks nothing. The other order
// would leave a path line without a name, which cannot be told from an
// administrator's and so is never retired.
//
// The claim was read before the lock, and commands and Kubernetes calls ran
// since: nothing is removed if a line it would remove has changed.
func RetireProjects(claim ProjectClaim, projectsFile, projidFile, stateDir string) error {
	unlock, err := lockMappings(stateDir)
	if err != nil {
		return err
	}
	defer unlock()
	if err := recoverMappings(stateDir, projectsFile, projidFile); err != nil {
		return err
	}
	if err := claimStillCovers(claim, projectsFile, projidFile); err != nil {
		return err
	}

	if len(claim.Paths) > 0 {
		for _, id := range claim.IDs {
			if err := removeLineFromFile(projectsFile, id+":", stateDir); err != nil {
				return fmt.Errorf("remove project id %s from %s: %w", id, projectsFile, err)
			}
		}
	}
	for _, name := range claim.Names {
		// As in RemoveProjectByPath: no name goes while its path can return.
		err := unretired(projectsFile, stateDir)
		if err == nil {
			err = removeLineFromFile(projidFile, name+":", stateDir)
		}
		if err != nil {
			return fmt.Errorf("remove project name %s from %s: %w", name, projidFile, err)
		}
	}
	return nil
}

// claimStillCovers fails if the files now record, for an ID or name in claim,
// anything claim does not list: a new path under a claimed ID (also one for a
// name line claimed alone), or a claimed name or ID remapped.
func claimStillCovers(claim ProjectClaim, projectsFile, projidFile string) error {
	projects, err := readMappingLines(projectsFile, "") // id:path
	if err != nil {
		return err
	}
	projids, err := readMappingLines(projidFile, "") // name:id
	if err != nil {
		return err
	}
	changed := func(file string, l mappingLine) error {
		return fmt.Errorf("mapping changed since it was read, nothing removed: line %q in %s", l.raw, file)
	}
	for _, l := range projects {
		if slices.Contains(claim.IDs, l.key) && !slices.Contains(claim.Paths, l.value) {
			return changed(projectsFile, l)
		}
	}
	for _, l := range projids {
		if slices.Contains(claim.IDs, l.value) != slices.Contains(claim.Names, l.key) {
			return changed(projidFile, l)
		}
	}
	return nil
}
