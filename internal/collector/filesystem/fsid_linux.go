//go:build linux

package filesystem

import "syscall"

// getFsidPair returns the two int32 components of the filesystem ID.
// On Linux, Go mangles C's __val field to X__val.
func getFsidPair(stat *syscall.Statfs_t) (int32, int32) {
	return stat.Fsid.X__val[0], stat.Fsid.X__val[1]
}
