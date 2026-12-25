package doctor

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

var ext4Modules = []string{"quota_tree", "quota_v2"}

const rootCaveat = "; ext4 does not enforce limits for a root writer over no_root_squash (see export-options)"

func (r *run) kernelModules() Check {
	if why := r.blocked(); why != "" {
		return result(Skipped, why)
	}
	if r.fsType != quota.FSTypeExt4 {
		return result(Skipped, "ext4 only")
	}
	release := ""
	if r.host.KernelRelease != nil {
		release = *r.host.KernelRelease
	}
	loaded, loadedOK := r.moduleNames("proc/modules")
	builtin, builtinOK := r.moduleNames(path.Join("lib/modules", release, "modules.builtin"))
	available, availableOK := r.moduleNames(path.Join("lib/modules", release, "modules.dep"))
	listed := release != "" && builtinOK && availableOK

	var found, notLoaded, absent, unknown []string
	for _, m := range ext4Modules {
		_, sysErr := os.Stat(filepath.Join(r.env.Root, "sys/module", m))
		switch {
		case sysErr == nil || loadedOK && loaded[m]:
			found = append(found, m+" loaded")
		case builtin[m]:
			found = append(found, m+" built in")
		case available[m]:
			notLoaded = append(notLoaded, m)
		case listed:
			absent = append(absent, m)
		default:
			unknown = append(unknown, m)
		}
	}
	fix := "Run 'sudo modprobe -a quota_tree quota_v2'; where 'modinfo' finds neither, install the kernel's module " +
		"package (on Ubuntu linux-modules-extra-$(uname -r); linux-azure-7.0 ships them in the base package)."
	switch {
	case len(notLoaded)+len(absent)+len(unknown) == 0:
		return result(OK, strings.Join(found, ", ")+rootCaveat)
	case r.enforced:
		// Enforcement cannot be on without the quota format.
		return result(OK, "limits are enforced, so the kernel has the ext4 quota format"+rootCaveat)
	case len(absent) > 0:
		return result(Fail, fmt.Sprintf("not provided by kernel %s: %s", release, strings.Join(absent, ", "))+rootCaveat).
			with(fix, docNotEnforced)
	case len(notLoaded) > 0:
		return result(Warn, "available but not loaded: "+strings.Join(notLoaded, ", ")+rootCaveat).with(fix, docNotEnforced)
	}
	return result(Warn, "cannot be decided from here whether these are built in or available: "+
		strings.Join(unknown, ", ")+rootCaveat).
		with("On the NFS server node run 'modinfo quota_tree' and 'modinfo quota_v2'. "+fix, docNotEnforced)
}

// moduleNames reads the module names of /proc/modules, modules.builtin or
// modules.dep, whose lines start with a name or a path to name.ko[.zst].
func (r *run) moduleNames(file string) (map[string]bool, bool) {
	data, err := r.read(file)
	if err != nil {
		return nil, false
	}
	names := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		name, _, _ := strings.Cut(path.Base(strings.TrimSuffix(fields[0], ":")), ".ko")
		names[name] = true
	}
	return names, true
}
