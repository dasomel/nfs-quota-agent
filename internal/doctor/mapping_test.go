package doctor

import (
	"os"
	"path/filepath"
	"testing"
)

func TestMappingFiles(t *testing.T) {
	want(t, newFixture(t, "btrfs").run(), "mapping-files", Skipped, "btrfs")
	for name, tc := range map[string]struct {
		projects, projid string // $B is the base path
		status           Status
		finding          string
	}{
		"consistent":   {"7:$B/a\n", "pv_a:7\n", OK, "1 project"},
		"half":         {"7:$B/a\n", "", Warn, "no matching name"},
		"outside":      {"7:/elsewhere/a\n", "pv_a:7\n", Warn, "outside"},
		"unfinished":   {"7:$B/a\n8", "pv_a:7\n", Warn, "unfinished"},
		"unfinished 2": {"", "pv_a", Warn, "unfinished"},
	} {
		f := newFixture(t, "xfs")
		f.write("etc/projects", expand(tc.projects, f.base))
		f.write("etc/projid", tc.projid)
		want(t, f.run(), "mapping-files", tc.status, tc.finding)
		if t.Failed() {
			t.Fatal(name)
		}
	}
}

func TestMappingFilesMissingUnreadableAndReplaced(t *testing.T) {
	f := newFixture(t, "xfs")
	if err := os.Remove(f.opts.ProjectsFile); err != nil {
		t.Fatal(err)
	}
	want(t, f.run(), "mapping-files", OK, "not present yet")
	if _, err := os.Stat(f.opts.ProjectsFile); !os.IsNotExist(err) {
		t.Error("the file was created", err)
	}

	f = newFixture(t, "xfs")
	f.opts.ProjidFile = filepath.Join(f.root, "export") // reading a directory fails
	want(t, f.run(), "mapping-files", Warn, "cannot read")

	f = newFixture(t, "xfs")
	f.linkCount["projid"] = 0
	want(t, f.run(), "mapping-files", Fail, "replaced")
}

// A later warning does not soften an earlier failure.
func TestMappingFailureStays(t *testing.T) {
	f := newFixture(t, "xfs")
	f.linkCount["projects"] = 0
	f.write("etc/projid", "pv_a:7\n")
	want(t, f.run(), "mapping-files", Fail, "replaced", "inconsistencies")
}
