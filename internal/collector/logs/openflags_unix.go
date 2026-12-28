//go:build unix

package logs

import "syscall"

// openLogFileFlags harden the open of a log file, which is a path an untrusted
// account may control: a log directory usually belongs to the service writing
// to it, so whoever takes that service over can create names inside it.
//
//   - O_NOFOLLOW makes the kernel refuse a symlink as the last path component.
//     Checking with Lstat and then opening would leave a window to swap the
//     file in between; here the check and the open are one syscall.
//   - O_NONBLOCK returns instead of waiting for a writer when the path is a
//     FIFO. It stays set for the life of the descriptor and does not affect
//     reads from a regular file.
//   - O_NOCTTY keeps a path that turns out to be a terminal from becoming this
//     process's controlling terminal before the type check rejects it.
const openLogFileFlags = syscall.O_NOFOLLOW | syscall.O_NONBLOCK | syscall.O_NOCTTY
