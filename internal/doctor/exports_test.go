package doctor

import "testing"

func TestExportOptions(t *testing.T) {
	for name, tc := range map[string]struct {
		file, content string
		status        Status
		finding       string
	}{
		"nothing readable": {"", "", Skipped, "not checked"},
		"root squashed":    {"etc/exports", "/data 10.0.0.0/8(rw,sync)\n", OK, "/data"},
		"no_root_squash":   {"etc/exports", "# c\n/data *(rw,no_root_squash)\n", Warn, "no_root_squash"},
		"default options":  {"etc/exports", "/data -rw,no_root_squash host\n", Warn, "no_root_squash"},
		"continued line":   {"etc/exports", "/data \\\n  *(rw,no_root_squash)\n", Warn, "no_root_squash"},
		"drop-in":          {"etc/exports.d/a.exports", "/data *(no_root_squash)\n", Warn, "no_root_squash"},
		"effective table":  {"var/lib/nfs/etab", "/data\t*(rw,sync,no_root_squash)\n", Warn, "etab"},
		"kernel table":     {"proc/fs/nfsd/exports", "# Version 1.1\n/data\t*(rw,no_root_squash,sync)\n", Warn, "nfsd"},
		"volume export":    {"etc/exports", "/data/pvc-1 *(no_root_squash)\n", Warn, "/data/pvc-1"},
		"parent export":    {"etc/exports", "/ *(no_root_squash)\n", Warn, "no_root_squash"},
		"anonymous root":   {"etc/exports", "/data *(rw,all_squash,anonuid=0)\n", Warn, "anonuid=0"},
		"sibling only":     {"etc/exports", "/data-other *(no_root_squash)\n", Skipped, "no export"},
		"commented":        {"etc/exports", "#/data *(no_root_squash)\n", Skipped, "no export"},
	} {
		f := newFixture(t, "ext4")
		f.opts.NFSBasePath = f.base
		if tc.file != "" {
			f.write(tc.file, tc.content)
		}
		c := want(t, f.run(), "export-options", tc.status, tc.finding)
		if c.Status == Skipped && (c.Fix == nil || !contains(*c.Fix, "exportfs -v")) {
			t.Error(name, "no manual command")
		}
		if t.Failed() {
			t.Fatal(name)
		}
	}
}

// The effective table wins over a configuration that was not re-exported.
func TestExportOptionsPrecedence(t *testing.T) {
	f := newFixture(t, "xfs")
	f.write("var/lib/nfs/etab", "/data\t*(rw,root_squash)\n")
	f.write("etc/exports", "/data *(no_root_squash)\n")
	want(t, f.run(), "export-options", OK, "etab")
}

func TestExportOptionsPartialSources(t *testing.T) {
	// The kernel table lists only what clients used: it cannot say "none".
	f := newFixture(t, "ext4")
	f.write("proc/fs/nfsd/exports", "/data\t*(rw,root_squash)\n")
	want(t, f.run(), "export-options", Skipped, "not checked")
	f.write("etc/exports", "/data *(no_root_squash)\n")
	want(t, f.run(), "export-options", Warn, "no_root_squash")

	// An unreadable drop-in may hold the risk.
	f = newFixture(t, "ext4")
	f.write("etc/exports", "/data *(rw)\n")
	f.mkdir("etc/exports.d/dir.exports")
	want(t, f.run(), "export-options", Skipped, "not checked")
}
