package agent

import (
	"errors"
	"io"
	"os"
	"path/filepath"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// D20 (#311): a directory's first limit is set only once its usage is known.
// With no limit known in force and no project, neither the start-up snapshot
// (which ages) nor the report (no row) says what it holds, so it is measured
// (measureForPass). Reason: the decision must not depend on when the agent
// started. Cost: one walk for each new volume that already holds something.
// Escape hatch: empty the directory, or ask for more.
//
// D21 (#311): data above the limit refuses, as for data there at start-up.
// Reason: one rule; applying would put the volume over its limit unnoticed.
// Alternative rejected: apply and report, which keeps two outcomes for the
// same data. Cost: a PV made on purpose over larger data gets no limit. Escape
// hatch: the same as D20's.
//
// D24 (#311): a walk that fails, runs out of time or is left for a later pass
// ends as it does for the start-up case (D5, D8, D13): no limit is set and the
// PV never says applied. Cost and escape hatch: as there.

// emptyDirectory says whether path is a directory with nothing in it. Anything
// that cannot be read is not empty, so that the walk reports why.
//
// D22 (#311): a newly provisioned directory is empty, and reading one name
// shows it: no walk, no report, no place in the deferred queue behind slow
// trees. Cost: one open and one directory read, under mu. Escape hatch: none
// needed; a directory with anything in it is measured.
func emptyDirectory(path string) bool {
	dir, err := os.Open(path) //nolint:gosec // G304: the PV directory checkPVPath accepted; only one name is read
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	_, err = dir.Readdirnames(1)
	return errors.Is(err, io.EOF)
}

// projectLines says what the projects file has for localPath: any line, and a
// line of a project other than projectName. A mapping that cannot be read
// counts as a line, so that the report is asked and its failure refuses.
//
// D23 (#311): another project's line is not a first apply: the apply conflicts
// and retireStaleMapping's own guard decides. No line means the report has no
// row to read. A line of this PV's project with no limit in force (an apply
// that failed) asks the report, and is walked without a row. btrfs has no
// mapping files and a qgroup row for every subvolume, so that number is used
// and only a path without a row is walked. Cost: a qgroup counts a write once
// it is committed, so data written seconds earlier may be missed. Escape
// hatch: `btrfs filesystem sync`.
func (a *QuotaAgent) projectLines(localPath, projectName string) (listed, other bool) {
	if a.fsType == quota.FSTypeBtrfs {
		return true, false
	}
	projects, err := quota.ReadProjectsFile(a.projectsFile)
	if err != nil {
		return true, false
	}
	names, err := quota.ReadProjidFile(a.projidFile)
	if err != nil {
		return true, false
	}
	for id, path := range projects {
		if filepath.Clean(path) == filepath.Clean(localPath) {
			listed = true
			other = other || names[id] != projectName
		}
	}
	return listed, other
}
