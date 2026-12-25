package doctor

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dasomel/nfs-quota-agent/internal/pvpath"
	"github.com/dasomel/nfs-quota-agent/internal/quota"
)

func trim(b []byte) string { return strings.TrimSpace(string(b)) }

func (r *run) basePath() Check {
	base := r.opts.NFSBasePath
	fix := "Point --nfs-base-path at the export directory as the agent sees it: the chart value " +
		"config.nfsBasePath, where nfsExport.hostPath is mounted."
	if !filepath.IsAbs(base) {
		return result(Fail, fmt.Sprintf("--nfs-base-path %q is not an absolute path", base)).with(fix, docNoStatus)
	}
	info, err := os.Stat(base)
	if err != nil {
		return result(Fail, fmt.Sprintf("cannot read %s: %v", base, err)).with(fix, docNoStatus)
	}
	if !info.IsDir() {
		return result(Fail, base+" is not a directory").with(fix, docNoStatus)
	}
	r.baseOK = true

	mount, err := r.mountOf(base)
	if err != nil {
		return result(Warn, fmt.Sprintf("%s is a directory; its mount is unknown: %v", base, err)).
			with("Run doctor on the NFS server node or in the agent pod; check the mount with 'findmnt -T "+base+"'.", "")
	}
	r.host.Mount = mount
	return result(OK, fmt.Sprintf("%s is a directory on mount %s (device %s, %s, options %s; %s), showing %s of that filesystem",
		base, mount.MountPoint, mount.Device, mount.FSType, mount.Options, mount.SuperOptions, mount.Root))
}

// mountOf returns the last mount with the longest mount point that holds path.
func (r *run) mountOf(path string) (*Mount, error) {
	data, err := r.read("proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		path = resolved
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	var found *Mount
	for _, line := range strings.Split(string(data), "\n") {
		left, right, ok := strings.Cut(line, " - ")
		l, rf := strings.Fields(left), strings.Fields(right)
		if !ok || len(l) < 6 || len(rf) < 3 {
			continue
		}
		point := unescape(l[4])
		// /var is a link on macOS, and in tests run there.
		resolved := point
		if p, err := filepath.EvalSymlinks(point); err == nil {
			resolved = p
		}
		if pvpath.Contains(resolved, path) && (found == nil || len(point) >= len(found.MountPoint)) {
			found = &Mount{MountPoint: point, Root: unescape(l[3]), Options: l[5],
				FSType: rf[0], Device: unescape(rf[1]), SuperOptions: rf[2]}
		}
	}
	if found == nil {
		return nil, fmt.Errorf("no mount in /proc/self/mountinfo holds %s", path)
	}
	return found, nil
}

// unescape decodes the \ooo escapes of mountinfo and exports files.
func unescape(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// blocked names the failed check that leaves the filesystem type unknown.
func (r *run) blocked() string {
	switch {
	case !r.baseOK:
		return "base-path failed"
	case r.fsType == "":
		return "filesystem failed"
	}
	return ""
}

func (r *run) filesystem() Check {
	if !r.baseOK {
		return result(Skipped, "base-path failed")
	}
	// The agent's own detection, so both see the same type.
	fsType, err := quota.DetectFSTypeWithFindmnt(r.opts.NFSBasePath)
	fix := "Put the export on XFS or ext4 mounted with prjquota, or on btrfs, and use a path without whitespace or quotes."
	if err != nil {
		return result(Fail, fmt.Sprintf("cannot detect the filesystem type: %v", err)).with(fix, docNotEnforced)
	}
	r.host.Filesystem = &fsType
	switch fsType {
	case quota.FSTypeXFS, quota.FSTypeExt4, quota.FSTypeBtrfs:
		r.fsType = fsType
		return result(OK, fsType+" is supported")
	}
	return result(Fail, fmt.Sprintf("%s is not supported (only xfs, ext4 and btrfs); the agent would not start", fsType)).
		with(fix, docNotEnforced)
}
