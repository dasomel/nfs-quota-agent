package doctor

import (
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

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
	var absent []string
	for _, file := range []string{projects, projid} {
		info, err := os.Stat(file)
		if os.IsNotExist(err) {
			absent = append(absent, file)
			continue
		}
		var data []byte
		if err == nil {
			data, err = os.ReadFile(file) // #nosec G304 -- the operator's mapping file, read only
		}
		if err != nil {
			add(Warn, fmt.Sprintf("cannot read %s: %v", file, err), "Run doctor as root.")
			continue
		}
		// A file replaced on the host leaves its single-file mount on the
		// unlinked old inode.
		if _, links, ok := r.env.FileID(info); ok && links == 0 {
			add(Fail, file+" was replaced on the host; the pod still uses the deleted file",
				"Restart the agent pod, then edit the file in place only.")
		}
		if !quota.WellFormedProjectFile(data) {
			add(Warn, file+" has an unfinished entry (a line without ':')", edit)
		}
	}

	mismatches, err := quota.CheckProjectFileConsistency(projects, projid)
	var paths map[string]string
	if err == nil {
		paths, err = quota.ReadProjectsFile(projects)
	}
	// An unreadable file is already reported above.
	if err != nil && len(problems) == 0 {
		add(Warn, fmt.Sprintf("cannot read the mapping files: %v", err), "Run doctor as root.")
	}
	if len(mismatches) > 0 {
		add(Warn, fmt.Sprintf("%d inconsistencies, first: %s", len(mismatches), mismatches[0]), edit)
	}
	var outside []string
	for _, p := range paths {
		if !pvpath.Contains(r.opts.NFSBasePath, p) {
			outside = append(outside, p)
		}
	}
	if len(outside) > 0 {
		slices.Sort(outside)
		add(Warn, fmt.Sprintf("%d entries have a path outside %s, first %s", len(outside), r.opts.NFSBasePath, outside[0]),
			"In a chart install the paths are the pod's (config.nfsBasePath); other entries may be an administrator's.")
	}

	if status != OK {
		return result(status, strings.Join(problems, "; ")).with(strings.Join(fixes, " "), docEnforcementFailed)
	}
	if len(absent) > 0 {
		return result(OK, strings.Join(absent, " and ")+" not present yet; the agent creates what it needs")
	}
	return result(OK, fmt.Sprintf("%s and %s are consistent, %d project(s)", projects, projid, len(paths)))
}
