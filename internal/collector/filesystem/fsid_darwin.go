//go:build darwin

package filesystem

import "syscall"

// getFsidPair returns the two int32 components of the filesystem ID.
// On Darwin, the field is exposed directly as Val.
func getFsidPair(stat *syscall.Statfs_t) (int32, int32) {
	return stat.Fsid.Val[0], stat.Fsid.Val[1]
}
