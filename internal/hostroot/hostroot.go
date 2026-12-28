// Package hostroot resolves host paths for an agent that may run in a container
// with the host's /proc and /sys mounted under a root (the DaemonSet's /host).
package hostroot

import "path/filepath"

// Path is the absolute path of the host's /<elems...> under root; an empty root
// is the agent's own filesystem.
func Path(root string, elems ...string) string {
	return filepath.Join(append([]string{string(filepath.Separator), root}, elems...)...)
}
