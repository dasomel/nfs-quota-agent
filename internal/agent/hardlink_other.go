//go:build !unix

package agent

import "os"

// hardLinkID finds no hard links on non-unix platforms, as
// status.GetDirAllocatedSize does not either.
func hardLinkID(os.FileInfo) (id [2]uint64, ok bool) { return id, false }
