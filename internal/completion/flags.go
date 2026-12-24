package completion

import (
	"flag"
	"strings"
)

// What a flag's value can be completed with, by flag name. The flags and their
// fixed values come from the parser; these are only hints.
var (
	dirFlags  = []string{"path", "nfs-base-path", "nfs-server-path", "state-dir"}
	fileFlags = []string{"kubeconfig", "file", "output", "projects-file", "projid-file",
		"audit-log", "audit-log-path", "history-path", "ha-active-file"}
	suggestions = map[string][]string{
		"provisioner-name": {"nfs.csi.k8s.io", "cluster.local/nfs-subdir-external-provisioner"},
		"sync-interval":    {"10s", "30s", "1m", "5m"},
		"metrics-addr":     {":9090", ":8080", ":9100"},
		"ui-addr":          {":8080", ":3000", ":9000"},
		"addr":             {":8080", ":3000", ":9000"},
		"n":                {"5", "10", "20", "50", "100"},
	}
)

type option struct {
	name      string
	usage     string
	takesArg  bool
	dir, file bool
	values    []string
}

// dashed is the flag as typed: -n, --path.
func (o option) dashed() string {
	if len(o.name) == 1 {
		return "-" + o.name
	}
	return "--" + o.name
}

func options(fs *flag.FlagSet) []option {
	var out []option
	if fs == nil {
		return out
	}
	fs.VisitAll(func(f *flag.Flag) {
		b, isBool := f.Value.(interface{ IsBoolFlag() bool })
		o := option{name: f.Name, usage: strings.ReplaceAll(f.Usage, "`", ""), takesArg: !isBool || !b.IsBoolFlag()}
		if c, ok := f.Value.(interface{ Choices() []string }); ok {
			o.values = c.Choices()
		} else {
			o.values = suggestions[f.Name]
		}
		for _, n := range dirFlags {
			o.dir = o.dir || n == f.Name
		}
		for _, n := range fileFlags {
			o.file = o.file || n == f.Name
		}
		out = append(out, o)
	})
	return out
}
