//go:build unix

package agent

import (
	"os"
	"syscall"
)

// hardLinkID identifies info's file by device and inode; ok is false unless it
// has more than one name.
func hardLinkID(info os.FileInfo) (id [2]uint64, ok bool) {
	st, isStat := info.Sys().(*syscall.Stat_t)
	if !isStat || uint64(st.Nlink) < 2 {
		return id, false
	}
	return [2]uint64{uint64(st.Dev), uint64(st.Ino)}, true
}
