//go:build unix

package doctor

import (
	"os"
	"syscall"
)

// FileID returns the inode and link count of info.
func FileID(info os.FileInfo) (inode, links uint64, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, 0, false
	}
	return uint64(st.Ino), uint64(st.Nlink), true //nolint:unconvert // Nlink is 16 or 32 bits on some platforms
}
