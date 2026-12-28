//go:build windows

package logs

// Windows has none of the open flags the unix build uses to refuse symlinks,
// FIFOs and terminals; the type check after the open still applies.
const openLogFileFlags = 0
