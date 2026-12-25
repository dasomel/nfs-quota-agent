//go:build !unix

package doctor

import "os"

// FileID is unknown off unix; the agent only runs on Linux.
func FileID(os.FileInfo) (inode, links uint64, ok bool) { return 0, 0, false }
