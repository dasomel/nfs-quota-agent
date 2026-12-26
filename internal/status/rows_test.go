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

package status

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// rowsExport is an export with the report and mapping files of one backend,
// placing a 1024 KB limit with 990 KB used on each volume.
func rowsExport(t *testing.T, fsType string, volumes ...string) (base, projects, projid string) {
	t.Helper()
	base = t.TempDir()
	var report, projectLines strings.Builder
	for i, v := range volumes {
		switch fsType {
		case "xfs":
			fmt.Fprintf(&report, "#%d 990 0 1024 00\n", i+1)
		case "ext4":
			fmt.Fprintf(&report, "#%d -- 990 0 1024 1 0 0\n", i+1)
		case "btrfs":
			fmt.Fprintf(&report, "0/%d 1013760 1013760 1048576 none %s\n", 257+i, v)
		}
		fmt.Fprintf(&projectLines, "%d:%s\n", i+1, filepath.Join(base, v))
		if err := os.MkdirAll(filepath.Join(base, v), 0o750); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	projects, projid = filepath.Join(dir, "projects"), filepath.Join(dir, "projid")
	for path, data := range map[string]string{projects: projectLines.String(), projid: ""} {
		if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(quota.SetCommandRunnerForTesting(toolOutput{fsType, report.String()}))
	return base, projects, projid
}

// managed is the row of a volume the report of rowsExport lists.
func managed() DirUsage {
	used, limit := uint64(990*1024), uint64(1024*1024)
	return DirUsage{Used: used, Quota: limit, QuotaPct: float64(used) / float64(limit) * 100}
}

// rowsByName is the rows keyed by their path below base, without the path.
func rowsByName(t *testing.T, base string, usages []DirUsage) map[string]DirUsage {
	t.Helper()
	rows := map[string]DirUsage{}
	for _, u := range usages {
		name, err := filepath.Rel(base, u.Path)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := rows[name]; ok {
			t.Errorf("two rows for %s", name)
		}
		u.Path = ""
		rows[name] = u
	}
	return rows
}

func assertRows(t *testing.T, base, fsType, projects, projid string, want map[string]DirUsage) {
	t.Helper()
	usages, _, err := ReadDirUsages(base, fsType, projects, projid)
	if err != nil {
		t.Fatal(err)
	}
	if got := rowsByName(t, base, usages); !reflect.DeepEqual(got, want) {
		t.Errorf("rows = %+v, want %+v", got, want)
	}
}

// A volume's own subdirectories are its data, not volumes.
func TestManagedVolumeWithSubdirectoriesIsOneRow(t *testing.T) {
	for _, fsType := range []string{"xfs", "ext4", "btrfs"} {
		t.Run(fsType, func(t *testing.T) {
			base, projects, projid := rowsExport(t, fsType, "pvc-x")
			writeSized(t, filepath.Join(base, "pvc-x", "data", "f"), 100)
			writeSized(t, filepath.Join(base, "pvc-x", "logs", "deep", "f"), 100)
			writeSized(t, filepath.Join(base, "pvc-x", "f"), 100)
			assertRows(t, base, fsType, projects, projid, map[string]DirUsage{"pvc-x": managed()})
		})
	}
}

func TestNamespaceLayoutRows(t *testing.T) {
	for _, fsType := range []string{"xfs", "ext4", "btrfs"} {
		t.Run(fsType, func(t *testing.T) {
			base, projects, projid := rowsExport(t, fsType, "ns/pvc-a", "ns/pvc-b")
			writeSized(t, filepath.Join(base, "ns", "pvc-a", "data", "f"), 100)
			assertRows(t, base, fsType, projects, projid,
				map[string]DirUsage{"ns/pvc-a": managed(), "ns/pvc-b": managed()})
		})
	}
}

// Directories the report does not know keep the discovery rule, also past the
// first batch of entries.
func TestUnmanagedDirectoryRows(t *testing.T) {
	base, projects, projid := rowsExport(t, "xfs")
	writeSized(t, filepath.Join(base, "flat", "f"), 100)
	writeSized(t, filepath.Join(base, "flat", ".cache", "f"), 1)
	writeSized(t, filepath.Join(base, "ns", "pvc-a", "f"), 200)
	writeSized(t, filepath.Join(base, "ns", ".snapshot", "f"), 1)
	writeSized(t, filepath.Join(base, ".hidden", "f"), 1)
	for i := range 1000 {
		writeSized(t, filepath.Join(base, "big", fmt.Sprintf("f%04d", i)), 0)
	}
	writeSized(t, filepath.Join(base, "big", "zz-1", "f"), 300)
	writeSized(t, filepath.Join(base, "big", "zz-2", "f"), 400)

	assertRows(t, base, "xfs", projects, projid, map[string]DirUsage{
		"flat":     {Used: 101},
		"ns/pvc-a": {Used: 200},
		"big/zz-1": {Used: 300},
		"big/zz-2": {Used: 400},
	})
}

func TestManagedNamespaceAndOrphanRows(t *testing.T) {
	base, projects, projid := rowsExport(t, "ext4", "pvc-x", "ns/pvc-a")
	writeSized(t, filepath.Join(base, "pvc-x", "data", "f"), 100)
	writeSized(t, filepath.Join(base, "ns", "orphan", "f"), 200)
	writeSized(t, filepath.Join(base, "gone", "f"), 300)

	assertRows(t, base, "ext4", projects, projid, map[string]DirUsage{
		"pvc-x":     managed(),
		"ns/pvc-a":  managed(),
		"ns/orphan": {Used: 200},
		"gone":      {Used: 300},
	})
}

// A directory with a limit of its own and volumes below it is still expanded,
// so a sibling that has no limit yet stays listed.
func TestLimitedDirectoryHoldingVolumesIsExpanded(t *testing.T) {
	base, projects, projid := rowsExport(t, "xfs", "ns", "ns/pvc-a")
	writeSized(t, filepath.Join(base, "ns", "new", "f"), 200)

	assertRows(t, base, "xfs", projects, projid, map[string]DirUsage{
		"ns":       managed(),
		"ns/pvc-a": managed(),
		"ns/new":   {Used: 200},
	})
}

// Every btrfs subvolume is in the report, so one without a limit is not taken
// for a volume: its directories are still listed.
func TestBtrfsSubvolumeWithoutLimitIsExpanded(t *testing.T) {
	base, projects, projid := rowsExport(t, "btrfs")
	t.Cleanup(quota.SetCommandRunnerForTesting(toolOutput{"btrfs", "0/257 16384 16384 none none ns\n"}))
	writeSized(t, filepath.Join(base, "ns", "pvc-a", "f"), 200)

	assertRows(t, base, "btrfs", projects, projid, map[string]DirUsage{"ns/pvc-a": {Used: 200}})
}

// Limits that are thrown away, or never read, do not change which directories
// are volumes. Only where neither the report nor the projects file names one
// does the directory rule alone apply.
func TestRowsWhileLimitsAreUnknown(t *testing.T) {
	setup := func(t *testing.T) (base, projects, projid string) {
		base, projects, projid = rowsExport(t, "xfs", "pvc-x")
		writeSized(t, filepath.Join(base, "pvc-x", "data", "f"), 100)
		writeSized(t, filepath.Join(base, "pvc-x", "f"), 50)
		return base, projects, projid
	}
	volume := map[string]DirUsage{"pvc-x": {Used: 150, LimitUnknown: true}}
	failing := fakeReportRunner{run: func(string, ...string) ([]byte, error) { return nil, errors.New("boom") }}

	t.Run("report denied", func(t *testing.T) {
		base, projects, projid := setup(t)
		t.Cleanup(quota.SetCommandRunnerForTesting(toolOutput{"xfs", denied}))
		assertRows(t, base, "xfs", projects, projid, volume)
	})
	t.Run("report failed", func(t *testing.T) {
		base, projects, projid := setup(t)
		t.Cleanup(quota.SetCommandRunnerForTesting(failing))
		assertRows(t, base, "xfs", projects, projid, volume)
	})
	t.Run("projid unreadable", func(t *testing.T) {
		base, projects, _ := setup(t)
		t.Cleanup(quota.SetCommandRunnerForTesting(toolOutput{"xfs", ""}))
		assertRows(t, base, "xfs", projects, t.TempDir(), volume)
	})
	t.Run("report failed and projects file unreadable", func(t *testing.T) {
		base, _, projid := setup(t)
		t.Cleanup(quota.SetCommandRunnerForTesting(failing))
		assertRows(t, base, "xfs", t.TempDir(), projid,
			map[string]DirUsage{"pvc-x/data": {Used: 100, LimitUnknown: true}})
	})
}

// Where no volume has a subdirectory there is nothing to leave out: every
// volume and every other directory is one row.
func TestRowsOfVolumesWithoutSubdirectories(t *testing.T) {
	for _, fsType := range []string{"xfs", "ext4", "btrfs"} {
		t.Run(fsType, func(t *testing.T) {
			base, projects, projid := rowsExport(t, fsType, "pvc-x", "ns/pvc-a")
			writeSized(t, filepath.Join(base, "pvc-x", "f"), 100)
			writeSized(t, filepath.Join(base, "ns", "pvc-a", "f"), 100)
			writeSized(t, filepath.Join(base, "orphan", "f"), 300)

			assertRows(t, base, fsType, projects, projid, map[string]DirUsage{
				"pvc-x":    managed(),
				"ns/pvc-a": managed(),
				"orphan":   {Used: 300},
			})
		})
	}
}

// Every directory above a volume holds volumes, not only the one directly above.
func TestDeeplyNestedVolumeKeepsAncestorsExpanded(t *testing.T) {
	for _, fsType := range []string{"xfs", "ext4", "btrfs"} {
		t.Run(fsType, func(t *testing.T) {
			base, projects, projid := rowsExport(t, fsType, "ns", "ns/g/pvc")
			writeSized(t, filepath.Join(base, "ns", "g", "f"), 10)
			writeSized(t, filepath.Join(base, "ns", "pending", "f"), 200)

			assertRows(t, base, fsType, projects, projid, map[string]DirUsage{
				"ns":         managed(),
				"ns/g":       {Used: 10},
				"ns/g/pvc":   managed(),
				"ns/pending": {Used: 200},
			})
		})
	}
}

// A volume with a named path below it is listed like any directory holding volumes.
func TestVolumeHoldingNestedVolumeIsExpanded(t *testing.T) {
	for _, fsType := range []string{"xfs", "ext4", "btrfs"} {
		t.Run(fsType, func(t *testing.T) {
			base, projects, projid := rowsExport(t, fsType, "v", "v/data/nested")
			writeSized(t, filepath.Join(base, "v", "data", "f"), 100)
			writeSized(t, filepath.Join(base, "v", "logs", "f"), 200)

			assertRows(t, base, fsType, projects, projid, map[string]DirUsage{
				"v":             managed(),
				"v/data":        {Used: 100},
				"v/data/nested": managed(),
				"v/logs":        {Used: 200},
			})
		})
	}
}

// A project without a limit below a directory still makes it one that holds volumes.
func TestUsageOnlyChildKeepsParentExpanded(t *testing.T) {
	reports := map[string]string{
		"xfs":   "#1 990 0 1024 00\n#2 990 0 0 00\n",
		"ext4":  "#1 -- 990 0 1024 1 0 0\n#2 -- 990 0 0 1 0 0\n",
		"btrfs": "0/257 1013760 1013760 1048576 none ns\n0/258 1013760 1013760 none none ns/a\n",
	}
	for fsType, report := range reports {
		t.Run(fsType, func(t *testing.T) {
			base, projects, projid := rowsExport(t, fsType, "ns", "ns/a")
			t.Cleanup(quota.SetCommandRunnerForTesting(toolOutput{fsType, report}))
			writeSized(t, filepath.Join(base, "ns", "b", "f"), 200)

			assertRows(t, base, fsType, projects, projid, map[string]DirUsage{
				"ns":   managed(),
				"ns/a": {Used: 990 * 1024},
				"ns/b": {Used: 200},
			})
		})
	}
}

// XFS and ext4: a directory with a project of its own is one unit of accounting,
// with or without a limit, and its subdirectories get no rows.
func TestUsageOnlyDirectoryIsOneRow(t *testing.T) {
	reports := map[string]string{"xfs": "#1 990 0 0 00\n", "ext4": "#1 -- 990 0 0 1 0 0\n"}
	for fsType, report := range reports {
		t.Run(fsType, func(t *testing.T) {
			base, projects, projid := rowsExport(t, fsType, "ns")
			t.Cleanup(quota.SetCommandRunnerForTesting(toolOutput{fsType, report}))
			writeSized(t, filepath.Join(base, "ns", "a", "f"), 100)
			writeSized(t, filepath.Join(base, "ns", "b", "f"), 200)

			assertRows(t, base, fsType, projects, projid,
				map[string]DirUsage{"ns": {Used: 990 * 1024}})
		})
	}
}

// While limits are unknown the projects file names the volumes, on ext4 too.
func TestProjectsFileNamesVolumesWhileLimitsAreUnknown(t *testing.T) {
	for _, fsType := range []string{"xfs", "ext4"} {
		t.Run(fsType, func(t *testing.T) {
			base, projects, projid := rowsExport(t, fsType, "pvc-x")
			writeSized(t, filepath.Join(base, "pvc-x", "data", "f"), 100)
			t.Cleanup(quota.SetCommandRunnerForTesting(fakeReportRunner{
				run: func(string, ...string) ([]byte, error) { return nil, errors.New("boom") },
			}))

			assertRows(t, base, fsType, projects, projid,
				map[string]DirUsage{"pvc-x": {Used: 100, LimitUnknown: true}})
		})
	}
}

// A directory above a path the projects file names holds volumes while limits
// are unknown, even if the file names that directory too.
func TestProjectsFileAncestorIsExpandedWhileLimitsAreUnknown(t *testing.T) {
	for _, fsType := range []string{"xfs", "ext4"} {
		t.Run(fsType, func(t *testing.T) {
			base, projects, projid := rowsExport(t, fsType, "ns", "ns/pvc")
			writeSized(t, filepath.Join(base, "ns", "pvc", "f"), 100)
			writeSized(t, filepath.Join(base, "ns", "pending", "f"), 200)
			t.Cleanup(quota.SetCommandRunnerForTesting(fakeReportRunner{
				run: func(string, ...string) ([]byte, error) { return nil, errors.New("boom") },
			}))

			assertRows(t, base, fsType, projects, projid, map[string]DirUsage{
				"ns/pvc":     {Used: 100, LimitUnknown: true},
				"ns/pending": {Used: 200, LimitUnknown: true},
			})
		})
	}
}

// A directory that cannot be listed is still a row.
func TestUnreadableDirectoryIsARow(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a directory whatever its mode")
	}
	base, projects, projid := rowsExport(t, "xfs")
	locked := filepath.Join(base, "locked")
	if err := os.Mkdir(locked, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) // #nosec G302 -- restores a test directory for removal

	assertRows(t, base, "xfs", projects, projid, map[string]DirUsage{"locked": {}})
}
