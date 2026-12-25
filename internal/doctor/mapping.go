package doctor

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// D5: a mapping file is read only if it is a regular file of at most 16 MiB.
// Reason: the path is the operator's; /dev/zero or a FIFO would exhaust the
// container's memory or hang. A link is followed, as the agent's readers do,
// and its target is what is checked. The agent has no maximum project count;
// 16 MiB is its probe bound of 4096 IDs times a 4096-byte line (PATH_MAX).
// Cost: a larger file is not examined. Escape hatch: check it by hand.
const maxMappingFileSize = 16 << 20

type mappingEntry struct {
	line       int
	key, value string
}

// mappingEntries splits data with the agent's own line parser and returns the
// entries and the numbers of the lines that are unfinished.
func mappingEntries(data []byte) (entries []mappingEntry, unfinished []int) {
	for i, text := range strings.Split(string(data), "\n") {
		if !quota.WellFormedProjectFile([]byte(text)) {
			unfinished = append(unfinished, i+1)
		}
		quota.ForEachMappingLine([]byte(text), func(key, value string) bool {
			entries = append(entries, mappingEntry{i + 1, key, value})
			return true
		})
	}
	return entries, unfinished
}

// repeats describes the lines whose field same repeats an earlier line's while
// the field other differs. The agent's parser silently keeps one of them.
func repeats(file, what string, entries []mappingEntry, same, other func(mappingEntry) string) []string {
	first := map[string]mappingEntry{}
	var found []string
	for _, e := range entries {
		old, ok := first[same(e)]
		if !ok {
			first[same(e)] = e
		} else if other(old) != other(e) {
			found = append(found, fmt.Sprintf("%s line %d repeats the %s of line %d", file, e.line, what, old.line))
		}
	}
	return found
}

// mappingFiles reports line numbers and counts only: the flags may name any
// file, and its content must not reach the output.
func (r *run) mappingFiles() Check {
	if r.fsType == quota.FSTypeBtrfs {
		return result(Skipped, "btrfs does not use the projects/projid files")
	}
	projects, projid := r.opts.ProjectsFile, r.opts.ProjidFile
	status := OK
	var problems, fixes []string
	add := func(s Status, problem, fix string) {
		if status != Fail {
			status = s
		}
		problems = append(problems, problem)
		if !slices.Contains(fixes, fix) {
			fixes = append(fixes, fix)
		}
	}
	const edit = "Edit the files in place (cp over them, not sed -i or mv) after checking whose each line is."
	const regular = "Point --projects-file and --projid-file at the mapping files."
	var absent []string
	var entries [2][]mappingEntry
	complete := true // both files were read or do not exist
	for i, file := range []string{projects, projid} {
		info, err := os.Stat(file)
		if os.IsNotExist(err) {
			absent = append(absent, file)
			continue
		}
		var data []byte
		if err == nil {
			// A file replaced on the host leaves its single-file mount on the
			// unlinked old inode.
			if _, links, ok := r.env.FileID(info); ok && links == 0 {
				add(Fail, file+" was replaced on the host; the pod still uses the deleted file",
					"Restart the agent pod, then edit the file in place only.")
			}
			switch {
			case !info.Mode().IsRegular():
				add(Fail, file+" is not a regular file; not read", regular)
				complete = false
				continue
			case info.Size() > maxMappingFileSize:
				add(Fail, fmt.Sprintf("%s is %d bytes, over %d; not read", file, info.Size(), maxMappingFileSize), regular)
				complete = false
				continue
			}
			data, err = os.ReadFile(file) // #nosec G304 -- the operator's mapping file, read only
		}
		if err != nil {
			add(Warn, fmt.Sprintf("cannot read %s: %v", file, err), "Run doctor as root.")
			complete = false
			continue
		}
		var unfinished []int
		entries[i], unfinished = mappingEntries(data)
		if len(unfinished) > 0 {
			add(Warn, fmt.Sprintf("%s has %d unfinished entries (a line without ':'), first at line %d",
				file, len(unfinished), unfinished[0]), edit)
		}
	}

	key := func(e mappingEntry) string { return e.key }
	value := func(e mappingEntry) string { return e.value }
	// projects lines are "id:path", projid lines "name:id".
	duplicates := slices.Concat(
		repeats(projects, "project ID", entries[0], key, value),
		repeats(projid, "name", entries[1], key, value),
		repeats(projid, "project ID", entries[1], value, key))
	if len(duplicates) > 0 {
		add(Warn, fmt.Sprintf("%d repeated entries, first: %s", len(duplicates), duplicates[0]), edit)
	}

	ids, named := map[string]bool{}, map[string]bool{}
	for _, e := range entries[0] {
		ids[e.key] = true
	}
	for _, e := range entries[1] {
		named[e.value] = true
	}
	if complete {
		var mismatches []string
		for _, e := range entries[0] {
			if !named[e.key] {
				mismatches = append(mismatches, fmt.Sprintf("%s line %d has no matching name in %s", projects, e.line, projid))
			}
		}
		for _, e := range entries[1] {
			if !ids[e.value] {
				mismatches = append(mismatches, fmt.Sprintf("%s line %d has no matching path in %s", projid, e.line, projects))
			}
		}
		if len(mismatches) > 0 {
			add(Warn, fmt.Sprintf("%d inconsistencies, first: %s", len(mismatches), mismatches[0]), edit)
		}
	}

	var outside []int
	for _, e := range entries[0] {
		if r.baseOK && !pvpath.Contains(r.opts.NFSBasePath, e.value) {
			outside = append(outside, e.line)
		}
	}
	if len(outside) > 0 {
		add(Warn, fmt.Sprintf("%d entries of %s have a path outside %s, first at line %d",
			len(outside), projects, r.opts.NFSBasePath, outside[0]),
			"In a chart install the paths are the pod's (config.nfsBasePath); other entries may be an administrator's.")
	}

	if status != OK {
		return result(status, strings.Join(problems, "; ")).with(strings.Join(fixes, " "), docEnforcementFailed)
	}
	if len(absent) > 0 {
		return result(OK, strings.Join(absent, " and ")+" not present yet; the agent creates what it needs")
	}
	return result(OK, fmt.Sprintf("%s and %s are consistent, %d project(s)", projects, projid, len(ids)))
}
