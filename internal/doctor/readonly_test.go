package doctor

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// matrix runs doctor over fixtures that reach every command it can issue, and
// returns the argv with the base path written as $B.
func matrix(t *testing.T, visit func(*fixture)) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, fsType := range []string{"xfs", "ext4", "btrfs", "nfs4"} {
		for _, fail := range []map[string]string{nil, {"findmnt": ""}, {"xfs_quota": "", "setquota": "", "btrfs": ""}} {
			f := newFixture(t, fsType)
			f.runner.fail = fail
			f.mkdir("export/a")
			f.mkdir("state")
			f.write("export/a/data", "x")
			f.write("etc/projects", "7:"+f.base+"/a\n8:/gone\n9")
			f.write("etc/projid", "pv_a:7\n")
			f.write("etc/exports", "/data *(no_root_squash)\n")
			f.objects = append(f.objects, pv("a", "/data/a"), pv("b", "/data/b"))
			if visit != nil {
				visit(f)
			}
			before := listing(t, f.root)
			f.run()
			if after := listing(t, f.root); before != after {
				t.Errorf("%s: files changed:\n%s\n---\n%s", fsType, before, after)
			}
			for _, c := range f.runner.calls {
				seen[strings.ReplaceAll(c, f.base, "$B")] = true
			}
			for _, a := range f.client.Actions() {
				if a.GetVerb() != "get" && a.GetVerb() != "list" {
					t.Error("API write", a.GetVerb(), a.GetResource())
				}
			}
		}
	}
	var out []string
	for c := range seen {
		out = append(out, c)
	}
	slices.Sort(out)
	return out
}

func listing(t *testing.T, root string) string {
	t.Helper()
	var b strings.Builder
	err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		fi, err := os.Lstat(p)
		if err != nil {
			return err
		}
		ino, _, _ := FileID(fi)
		fmt.Fprintf(&b, "%s %v %d %d %d\n", p, fi.Mode(), fi.Size(), fi.ModTime().UnixNano(), ino)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// Adding a command line to doctor needs a review: it runs privileged on the NFS
// server. Extend this list only with commands that change nothing.
func TestCommandAllowList(t *testing.T) {
	want := []string{
		"btrfs --version",
		"btrfs qgroup show $B",
		"df -T $B",
		"findmnt -n -o FSTYPE $B",
		"setquota -V",
		"xfs_quota -V",
		"xfs_quota -x -c state $B",
		"xfs_quota -x -f -c state -p $B",
	}
	if got := matrix(t, nil); !slices.Equal(got, want) {
		t.Errorf("commands:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestNothingMutates(t *testing.T) {
	mutating := []string{"limit", "project -s", "setquota -P", "chattr", "quota enable", "mount ", "modprobe", "quotaon", "qgroup limit", "create", "delete"}
	for _, c := range matrix(t, nil) {
		for _, verb := range mutating {
			if strings.Contains(c, verb) {
				t.Errorf("mutating command %q", c)
			}
		}
	}
}
