package doctor

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// matrix runs doctor over fixtures that reach every command it can issue, and
// returns the argv with the base path written as $B. The variants cover limits
// not enforced, HA standby and active, tools missing and failing, and an API
// that is unreachable or forbids.
func matrix(t *testing.T, visit func(*fixture)) []string {
	t.Helper()
	seen := map[string]bool{}
	for _, fsType := range []string{"xfs", "ext4", "btrfs", "nfs4"} {
		for variant, setup := range map[string]func(*fixture){
			"healthy":    func(*fixture) {},
			"no findmnt": func(f *fixture) { f.runner.fail = map[string]string{"findmnt": ""} },
			"tools fail": func(f *fixture) { f.runner.fail = map[string]string{"xfs_quota": "", "setquota": "", "btrfs": ""} },
			"no state":   func(f *fixture) { f.runner.state = "" },
			"state off":  func(f *fixture) { f.runner.state = "Project quota state on /x\n Enforcement: OFF\n" },
			"quotas off": func(f *fixture) { f.runner.fail = map[string]string{"btrfs qgroup show": "quotas not enabled"} },
			"standby":    func(f *fixture) { f.opts.HAActiveFile = f.base + "/none" },
			"ha active":  func(f *fixture) { f.opts.HAActiveFile, f.runner.state = f.opts.ProjidFile, "" },
			"no tools":   func(f *fixture) { f.missing = map[string]bool{"xfs_quota": true, "setquota": true, "btrfs": true} },
			"unreachable": func(f *fixture) {
				f.env.Client = func() (kubernetes.Interface, error) { return nil, errors.New("unreachable") }
			},
			"forbidden": func(f *fixture) {
				f.client = fake.NewClientset()
				f.client.PrependReactor("*", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "x"}, "", errors.New("denied"))
				})
			},
		} {
			f := newFixture(t, fsType)
			f.mkdir("export/a")
			f.mkdir("state")
			f.write("export/a/data", "x")
			f.write("etc/projects", "7:"+f.base+"/a\n8:/gone\n9")
			f.write("etc/projid", "pv_a:7\n")
			f.write("etc/exports", "/data *(no_root_squash)\n")
			f.objects = append(f.objects, pv("a", "/data/a"), pv("b", "/data/b"))
			setup(f)
			if visit != nil {
				visit(f)
			}
			before := listing(t, f.root)
			f.run()
			if after := listing(t, f.root); before != after {
				t.Errorf("%s %s: files changed:\n%s\n---\n%s", fsType, variant, before, after)
			}
			for _, c := range f.runner.calls {
				seen[strings.ReplaceAll(c, f.base, "$B")] = true
			}
			if f.client != nil {
				for _, a := range f.client.Actions() {
					if a.GetVerb() != "get" && a.GetVerb() != "list" {
						t.Error("API write", a.GetVerb(), a.GetResource())
					}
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
