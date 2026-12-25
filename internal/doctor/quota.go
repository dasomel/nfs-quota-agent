package doctor

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

// requiredTools lists what internal/quota runs per filesystem: ext4 asks
// xfs_quota for the enforcement state, sets limits with setquota, reports with
// repquota and tags directories with chattr.
var requiredTools = map[string][]string{
	quota.FSTypeXFS:   {"xfs_quota"},
	quota.FSTypeExt4:  {"xfs_quota", "setquota", "repquota", "chattr"},
	quota.FSTypeBtrfs: {"btrfs"},
}

// startupChecks are the gates the agent passes before it starts.
var startupChecks = map[string]func(string) error{
	quota.FSTypeXFS:   quota.CheckXFSQuotaAvailable,
	quota.FSTypeExt4:  quota.CheckExt4QuotaAvailable,
	quota.FSTypeBtrfs: quota.CheckBtrfsQuotaAvailable,
}

func (r *run) missingTools(tools ...string) []string {
	var missing []string
	for _, tool := range tools {
		if _, err := r.env.LookPath(tool); err != nil {
			missing = append(missing, tool)
		}
	}
	return missing
}

func (r *run) tools() Check {
	if why := r.blocked(); why != "" {
		return result(Skipped, why)
	}
	tools := requiredTools[r.fsType]
	fix := "Install the quota tools (the agent image has them: xfsprogs-extra, quota-tools, e2fsprogs, btrfs-progs), " +
		"or run doctor in the agent pod."
	if missing := r.missingTools(tools...); len(missing) > 0 {
		return result(Fail, "not on PATH: "+strings.Join(missing, ", ")).with(fix, docEnforcementFailed)
	}
	if err := startupChecks[r.fsType](r.opts.NFSBasePath); err != nil {
		return result(Fail, fmt.Sprintf("the agent would not start: %v", err)).with(fix, docNotEnforced)
	}
	return result(OK, "found "+strings.Join(tools, ", "))
}

func (r *run) enforcement() Check {
	if why := r.blocked(); why != "" {
		return result(Skipped, why)
	}
	// As QuotaAgent.HAActive and refreshEnforcement: a standby is not asked,
	// because a read-only mount reports nothing enforced.
	if r.opts.HAActiveFile != "" {
		if _, err := os.Stat(r.opts.HAActiveFile); err != nil {
			return result(Skipped, "HA standby ("+r.opts.HAActiveFile+" is absent); run doctor on the active node")
		}
	}
	// CheckEnforcement runs xfs_quota for ext4 too.
	tool := "xfs_quota"
	if r.fsType == quota.FSTypeBtrfs {
		tool = "btrfs"
	}
	if len(r.missingTools(tool)) > 0 {
		return result(Skipped, tool+" is not on PATH")
	}
	err := quota.CheckEnforcement(r.fsType, r.opts.NFSBasePath)
	switch {
	case err == nil:
		r.enforced = true
		return result(OK, "project limits are enforced")
	case errors.Is(err, quota.ErrNotEnforced):
		return result(Fail, err.Error()).with(map[string]string{
			quota.FSTypeXFS:   "Unmount and mount the filesystem again with prjquota (remount does not turn it on).",
			quota.FSTypeExt4:  "Enable the project and quota features, mount with prjquota, and check the quota kernel modules.",
			quota.FSTypeBtrfs: "Run 'btrfs quota enable' on the filesystem.",
		}[r.fsType], docNotEnforced)
	}
	return result(Warn, fmt.Sprintf("enforcement could not be determined: %v", err)).
		with("Run doctor as root in the agent pod or on the NFS server node.", docNotEnforced)
}

// btrfsRootInode is the inode number of the top directory of every btrfs
// subvolume (BTRFS_FIRST_FREE_OBJECTID).
const btrfsRootInode = 256

// D2: subvolumes are recognised by their inode number, not with one
// 'btrfs subvolume show' per volume. Reason: reading it runs no command. Cost:
// it relies on the btrfs on-disk convention. Escape hatch: run
// 'btrfs subvolume show <dir>'.
func (r *run) btrfsSubvolumes() Check {
	if why := r.blocked(); why != "" {
		return result(Skipped, why)
	}
	if r.fsType != quota.FSTypeBtrfs {
		return result(Skipped, "btrfs only")
	}
	manual := "sudo btrfs subvolume show <volume-directory>"
	c := r.listCluster()
	if c.err != nil {
		return result(Skipped, fmt.Sprintf("PersistentVolumes not listed: %v", c.err)).with(manual, "")
	}
	var total int
	var plain []string
	for _, v := range c.volumes {
		info, err := os.Stat(v.local.Path)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return statSkipped(v.name, err).with(manual, "")
		}
		if err != nil || !info.IsDir() {
			continue
		}
		total++
		if ino, _, ok := r.env.FileID(info); !ok || ino != btrfsRootInode {
			plain = append(plain, v.local.Path)
		}
	}
	switch {
	case total == 0:
		return result(Skipped, "no volume directory to check").with(manual, "")
	case len(plain) > 0:
		return result(Fail, fmt.Sprintf("%d of %d volume directories are not subvolumes, first %s", len(plain), total, plain[0])).
			with("Create each volume directory as a subvolume ('btrfs subvolume create'); a limit cannot be set otherwise.",
				docEnforcementFailed)
	}
	return result(OK, fmt.Sprintf("%d of %d volume directories are subvolumes", total, total))
}
