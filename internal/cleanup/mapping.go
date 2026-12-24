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

package cleanup

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// D11: a mapping line is a candidate only if the parser and the remover read it
// alike: it starts with "key:" and its ID is a canonical decimal (a name line
// is exactly "name:id"). Any other line naming the same number still counts as
// a claim on it. Reason: quota.RemoveLineFromFile matches raw prefixes, while
// quota.ForEachMappingLine trims, and the quota tools read numbers, not text.
// Cost: a hand-edited or CRLF line keeps its project listed or ignored until
// fixed. Escape hatch: rewrite the line as the agent writes it.
type mappingLine struct {
	raw, key, value string
	id              uint64 // the number the line claims, if numbered
	numbered, exact bool
}

// readLines parses a mapping file, taking the ID from the key in the projects
// file and from the value in the projid file.
func readLines(file string, idIsKey bool) ([]mappingLine, error) {
	data, err := os.ReadFile(filepath.Clean(file))
	if err != nil {
		return nil, err
	}
	var lines []mappingLine
	for _, raw := range strings.Split(string(data), "\n") {
		quota.ForEachMappingLine([]byte(raw), func(key, value string) bool {
			l := mappingLine{raw: raw, key: key, value: value}
			id := value
			if idIsKey {
				id = key
				l.exact = strings.HasPrefix(raw, key+":")
			} else {
				l.exact = raw == key+":"+value
			}
			n, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(id), "+"), 10, 64)
			l.id, l.numbered = n, err == nil
			l.exact = l.exact && l.numbered && strconv.FormatUint(n, 10) == id
			lines = append(lines, l)
			return true
		})
	}
	return lines, nil
}

func readBothLines(opts Options) (projects, projid []mappingLine, err error) {
	if projects, err = readLines(opts.ProjectsFile, true); err != nil {
		return nil, nil, fmt.Errorf("failed to read projects file: %w", err)
	}
	if projid, err = readLines(opts.ProjidFile, false); err != nil {
		return nil, nil, fmt.Errorf("failed to read projid file: %w", err)
	}
	return projects, projid, nil
}

// exactLines fails if a line claiming id's number is not one the remover can
// delete as read.
func exactLines(id string, opts Options) error {
	n, err := strconv.ParseUint(id, 10, 32)
	if err != nil {
		return err
	}
	projects, projid, err := readBothLines(opts)
	if err != nil {
		return err
	}
	for _, l := range append(projects, projid...) {
		if l.numbered && l.id == n && !l.exact {
			return fmt.Errorf("mapping line %q for project id %d is not written as the agent writes it", l.raw, n)
		}
	}
	return nil
}

// verifyRetired reads the files again: a rewrite that reported success may
// still have left a line.
func verifyRetired(claim quota.ProjectClaim, opts Options) error {
	projects, projid, err := readBothLines(opts)
	if err != nil {
		return err
	}
	for _, l := range projects {
		if len(claim.Paths) > 0 && l.numbered && slices.Contains(claim.IDs, strconv.FormatUint(l.id, 10)) {
			return fmt.Errorf("line %q is still in %s", l.raw, opts.ProjectsFile)
		}
	}
	for _, l := range projid {
		if slices.Contains(claim.Names, l.key) {
			return fmt.Errorf("line %q is still in %s", l.raw, opts.ProjidFile)
		}
	}
	return nil
}
