package doctor

import (
	"path/filepath"
	"testing"
)

func TestTools(t *testing.T) {
	for fsType, tools := range map[string][]string{
		"xfs": {"xfs_quota"}, "ext4": {"xfs_quota", "setquota", "repquota", "chattr"}, "btrfs": {"btrfs"},
	} {
		want(t, newFixture(t, fsType).run(), "tools", OK, tools...)
		for _, tool := range tools {
			f := newFixture(t, fsType)
			f.missing[tool] = true
			want(t, f.run(), "tools", Fail, "not on PATH: "+tool)
		}
	}
}

func TestToolsStartupGate(t *testing.T) {
	for fsType, argv := range map[string]string{"xfs": "xfs_quota -x -c state", "ext4": "setquota -V", "btrfs": "btrfs --version"} {
		f := newFixture(t, fsType)
		f.runner.fail = map[string]string{argv: "boom"}
		want(t, f.run(), "tools", Fail, "agent would not start")
	}
}

func TestEnforcement(t *testing.T) {
	for _, tc := range []struct {
		fsType, state string
		fail          map[string]string
		status        Status
		finding       string
	}{
		{"xfs", stateOn, nil, OK, "enforced"},
		{"ext4", stateOn, nil, OK, "enforced"},
		{"xfs", "", nil, Fail, "not enforced"},
		{"ext4", "Project quota state on /x\n  Enforcement: OFF\n", nil, Fail, "Enforcement: OFF"},
		{"xfs", "what\n", nil, Warn, "could not be determined"},
		{"btrfs", "", nil, OK, "enforced"},
		{"btrfs", "", map[string]string{"btrfs qgroup show": "ERROR: quotas not enabled"}, Fail, "quotas not enabled"},
	} {
		f := newFixture(t, tc.fsType)
		f.runner.state, f.runner.fail = tc.state, tc.fail
		want(t, f.run(), "enforcement", tc.status, tc.finding)
	}
}

func TestEnforcementSkipped(t *testing.T) {
	f := newFixture(t, "xfs")
	f.missing["xfs_quota"] = true
	want(t, f.run(), "enforcement", Skipped, "xfs_quota")

	// As the agent: a standby is not asked.
	f = newFixture(t, "xfs")
	f.runner.state = ""
	f.opts.HAActiveFile = filepath.Join(f.root, "ha-active")
	want(t, f.run(), "enforcement", Skipped, "standby")
	f = newFixture(t, "xfs")
	f.opts.HAActiveFile = filepath.Join(f.root, "etc/projects")
	want(t, f.run(), "enforcement", OK)
}

func TestBtrfsSubvolumes(t *testing.T) {
	want(t, newFixture(t, "xfs").run(), "btrfs-subvolumes", Skipped, "btrfs only")

	f := newFixture(t, "btrfs")
	f.mkdir("export/a")
	f.mkdir("export/b")
	f.objects = append(f.objects, pv("a", "/data/a"), pv("b", "/data/b"))
	f.inodes["a"], f.inodes["b"] = 256, 256
	want(t, f.run(), "btrfs-subvolumes", OK, "2 of 2")

	f.client, f.inodes["b"] = nil, 999
	want(t, f.run(), "btrfs-subvolumes", Fail, "1 of 2", filepath.Join(f.base, "b"))

	want(t, newFixture(t, "btrfs").run(), "btrfs-subvolumes", Skipped, "no volume directory")
}
