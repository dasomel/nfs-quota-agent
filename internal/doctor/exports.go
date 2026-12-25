package doctor

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
)

type export struct {
	path string
	risk string // the option that lets a client write as root, or ""
}

type exportSource struct {
	name    string
	files   []string
	partial bool // can show a risk, never that there is none
}

// exportSources are read in order; the first that can answer wins. etab is
// exportfs' effective table, the kernel table holds only what clients have
// used, and the configuration files may not have been re-exported.
func (r *run) exportSources() []exportSource {
	dropIns, _ := filepath.Glob(filepath.Join(r.env.Root, "etc/exports.d", "*.exports"))
	config := []string{"etc/exports"}
	for _, f := range dropIns {
		if rel, err := filepath.Rel(r.env.Root, f); err == nil {
			config = append(config, rel)
		}
	}
	return []exportSource{
		{name: "/var/lib/nfs/etab", files: []string{"var/lib/nfs/etab"}},
		{name: "/proc/fs/nfsd/exports", files: []string{"proc/fs/nfsd/exports"}, partial: true},
		{name: "/etc/exports", files: config},
	}
}

func parseExports(data []byte) []export {
	var out []export
	text := strings.ReplaceAll(string(data), "\\\n", " ")
	for _, line := range strings.Split(text, "\n") {
		line, _, _ = strings.Cut(line, "#")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		e := export{path: unescape(strings.Trim(fields[0], `"`))}
		options := strings.FieldsFunc(strings.Join(fields[1:], " "), func(c rune) bool {
			return strings.ContainsRune("(), \t", c)
		})
		// "-rw,no_root_squash" sets the defaults of the line.
		has := func(option string) bool {
			return slices.ContainsFunc(options, func(o string) bool { return strings.TrimPrefix(o, "-") == option })
		}
		switch {
		case has("no_root_squash"):
			e.risk = "no_root_squash"
		case has("anonuid=0"):
			e.risk = "anonuid=0"
		}
		out = append(out, e)
	}
	return out
}

func (r *run) exportOptions() Check {
	dirs := []string{r.opts.NFSBasePath, r.opts.NFSServerPath}
	manual := "Run 'sudo exportfs -v' on the NFS server node and check the export for no_root_squash."
	for _, source := range r.exportSources() {
		var matched, risky []string
		partial := source.partial
		for _, file := range source.files {
			data, err := r.read(file)
			if err != nil {
				if !os.IsNotExist(err) {
					partial = true
					manual += fmt.Sprintf(" (%v)", err)
				}
				continue
			}
			for _, e := range parseExports(data) {
				covers := func(dir string) bool {
					return dir != "" && (pvpath.Contains(e.path, dir) || pvpath.Contains(dir, e.path))
				}
				if !filepath.IsAbs(e.path) || !slices.ContainsFunc(dirs, covers) {
					continue
				}
				matched = append(matched, e.path)
				if e.risk != "" {
					risky = append(risky, e.path+" has "+e.risk)
				}
			}
		}
		switch {
		case len(risky) > 0:
			return result(Warn, fmt.Sprintf("%s (from %s): a root client writes as root, and ext4 then does not enforce "+
				"the limit; XFS and btrfs still do", strings.Join(slices.Compact(risky), ", "), source.name)).
				with("Export with root_squash (the default) and run tenant workloads as non-root.", docPastLimit)
		case len(matched) > 0 && !partial:
			return result(OK, fmt.Sprintf("%s: no client writes as root (from %s)",
				strings.Join(slices.Compact(matched), ", "), source.name))
		}
	}
	return result(Skipped, "not checked: no export entry for "+strings.Join(slices.Compact(dirs), " or ")+
		" is readable from here (the agent pod does not see the server's export table)").with(manual, docPastLimit)
}
