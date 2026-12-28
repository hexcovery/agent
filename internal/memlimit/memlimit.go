// Package memlimit points Go's garbage collector at the cgroup's memory cap.
//
// Without it the GC only knows GOGC: it lets the heap reach twice the live set
// before collecting, so a process holding 200 MiB of live data sits at 400 MiB
// of RSS and is killed at a 512 MiB cap with half of that being garbage it
// would have collected on request. The bounded export queue limits one
// consumer of memory; this limits every other one, and turns pressure into GC
// work instead of a kill.
//
// The limit is soft: the runtime never fails an allocation because of it, it
// collects harder. Trading CPU for staying alive is the right trade for an
// agent whose alternative is being killed and losing everything queued.
package memlimit

import (
	"log/slog"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
)

// Headroom for what the limit does not cover: goroutine stacks, the runtime's
// own structures, and anything mapped outside the Go heap.
const heapShare = 90

const (
	cgroupRoot = "/sys/fs/cgroup"
	selfCgroup = "/proc/self/cgroup"
)

// Apply reads the cgroup memory cap and hands the GC a soft limit below it.
// It does nothing when there is no cap, when GOMEMLIMIT is already set (the
// operator's choice wins), or on a platform without cgroups.
func Apply() {
	if _, ok := os.LookupEnv("GOMEMLIMIT"); ok {
		return
	}
	// Unreadable is a platform without cgroups, whose root holds no cap either.
	self, _ := os.ReadFile(selfCgroup)
	capped, ok := cgroupLimit(cgroupRoot, string(self))
	if !ok {
		return
	}
	limit := capped / 100 * heapShare
	debug.SetMemoryLimit(limit)
	slog.Info("GC memory limit set from the cgroup", "cgroup_bytes", capped, "gc_limit_bytes", limit)
}

// limitFiles lists where the cap can be, given /proc/self/cgroup: the process's
// own cgroup (a systemd unit's on a host), then the root, which is where a
// container finds its own when the path it is given is the host's. Both cgroup
// versions express the value the kernel's OOM killer acts on.
func limitFiles(root, self string) []string {
	var files []string
	for line := range strings.Lines(self) {
		fields := strings.SplitN(strings.TrimSpace(line), ":", 3)
		if len(fields) != 3 {
			continue
		}
		if controllers, path := fields[1], fields[2]; controllers == "" {
			files = append(files, filepath.Join(root, path, "memory.max"))
		} else if slices.Contains(strings.Split(controllers, ","), "memory") {
			files = append(files, filepath.Join(root, "memory", path, "memory.limit_in_bytes"))
		}
	}
	return append(files,
		filepath.Join(root, "memory.max"),
		filepath.Join(root, "memory", "memory.limit_in_bytes"))
}

func cgroupLimit(root, self string) (int64, bool) {
	for _, path := range limitFiles(root, self) {
		data, err := os.ReadFile(path) //#nosec G304 -- paths the kernel names, not user input
		if err != nil {
			continue
		}
		raw := strings.TrimSpace(string(data))
		// "max" on v2, and v1 reports a number near 2^63 when uncapped.
		if raw == "max" {
			return 0, false
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || n <= 0 || n > 1<<62 {
			return 0, false
		}
		return n, true
	}
	return 0, false
}
