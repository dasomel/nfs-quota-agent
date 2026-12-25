package doctor

import "testing"

const (
	builtinBoth = "kernel/fs/quota/quota_tree.ko\nkernel/fs/quota/quota_v2.ko\n"
	depBoth     = "kernel/fs/quota/quota_tree.ko.zst:\nkernel/fs/quota/quota_v2.ko.zst: kernel/fs/quota/quota_tree.ko.zst\n"
)

func TestKernelModules(t *testing.T) {
	for name, tc := range map[string]struct {
		files   map[string]string
		status  Status
		finding string
	}{
		"loaded":     {map[string]string{"proc/modules": "quota_tree 1 1 - Live 0\nquota_v2 1 0 - Live 0\n"}, OK, "loaded"},
		"sys":        {map[string]string{"sys/module/quota_tree/refcnt": "1", "sys/module/quota_v2/refcnt": "1"}, OK, "loaded"},
		"built in":   {map[string]string{"lib/modules/6.8.0-test/modules.builtin": builtinBoth}, OK, "built in"},
		"not loaded": {map[string]string{"lib/modules/6.8.0-test/modules.dep": depBoth}, Warn, "not loaded"},
		"absent": {map[string]string{"lib/modules/6.8.0-test/modules.builtin": "", "lib/modules/6.8.0-test/modules.dep": ""},
			Fail, "not provided"},
		"undecided":  {nil, Warn, "cannot be decided"},
		"only dep":   {map[string]string{"lib/modules/6.8.0-test/modules.dep": ""}, Warn, "cannot be decided"},
		"one of two": {map[string]string{"proc/modules": "quota_tree 1 1 - Live 0\n"}, Warn, "quota_v2"},
	} {
		f := newFixture(t, "ext4")
		f.runner.state = "" // not enforced, so nothing is proven by it
		for file, content := range tc.files {
			f.write(file, content)
		}
		want(t, f.run(), "kernel-modules", tc.status, tc.finding, "no_root_squash")
		if t.Failed() {
			t.Fatal(name)
		}
	}
}

func TestKernelModulesProvenByEnforcement(t *testing.T) {
	want(t, newFixture(t, "ext4").run(), "kernel-modules", OK, "enforced")
	want(t, newFixture(t, "xfs").run(), "kernel-modules", Skipped, "ext4 only")
}
