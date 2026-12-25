package doctor

import (
	"path/filepath"
	"testing"
)

func TestBasePath(t *testing.T) {
	f := newFixture(t, "xfs")
	r := f.run()
	want(t, r, "base-path", OK, "/dev/sdb1", "xfs", "rw,relatime", "prjquota", "/data")
	if r.Host.Mount == nil || r.Host.Mount.Root != "/data" || r.Host.Mount.MountPoint != f.base {
		t.Errorf("mount %+v", r.Host.Mount)
	}
	if r.Host.KernelRelease == nil || *r.Host.KernelRelease != "6.8.0-test" {
		t.Error(r.Host.KernelRelease)
	}
}

func TestBasePathWithoutMountTable(t *testing.T) {
	f := newFixture(t, "xfs")
	f.write("proc/self/mountinfo", "garbage\n")
	want(t, f.run(), "base-path", Warn, "mount")
}

func TestMissingBasePathSkipsDependents(t *testing.T) {
	for name, path := range map[string]string{"missing": "nope", "file": "etc/projects"} {
		f := newFixture(t, "xfs")
		f.opts.NFSBasePath = filepath.Join(f.root, path)
		r := f.run()
		want(t, r, "base-path", Fail)
		for _, id := range []string{"filesystem", "tools", "enforcement", "kernel-modules", "btrfs-subvolumes", "server-path"} {
			want(t, r, id, Skipped, "base-path")
		}
		if len(f.runner.calls) != 0 {
			t.Error(name, f.runner.calls)
		}
		if !r.Failed() {
			t.Error(name, "not failed")
		}
	}
}

func TestFilesystem(t *testing.T) {
	r := newFixture(t, "nfs4").run()
	want(t, r, "filesystem", Fail, "nfs4")
	for _, id := range []string{"tools", "enforcement", "kernel-modules", "btrfs-subvolumes"} {
		want(t, r, id, Skipped, "filesystem")
	}

	f := newFixture(t, "xfs")
	f.runner.fail = map[string]string{"findmnt": "", "df": ""}
	want(t, f.run(), "filesystem", Fail, "detect")

	want(t, newFixture(t, "ext4").run(), "filesystem", OK, "ext4")
}
