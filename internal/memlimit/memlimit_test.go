package memlimit

import (
	"os"
	"path/filepath"
	"testing"
)

// An uncapped cgroup must leave the GC alone. Reading "max" as a number would
// hand the runtime a nonsense limit, and reading the near-2^63 sentinel that
// cgroup v1 reports when uncapped would do the same.
func TestUncappedCgroupIsNotALimit(t *testing.T) {
	for _, raw := range []string{"max", "9223372036854771712", "", "0", "-1"} {
		root := t.TempDir()
		writeCap(t, root, "memory.max", raw)

		if _, ok := cgroupLimit(root, "0::/\n"); ok {
			t.Errorf("%q was read as a memory cap", raw)
		}
	}
}

func TestARealCapIsReadAndLeavesHeadroom(t *testing.T) {
	root := t.TempDir()
	writeCap(t, root, "memory.max", "536870912")

	got, ok := cgroupLimit(root, "0::/\n")
	if !ok {
		t.Fatal("a 512 MiB cap was not read")
	}
	if got != 536870912 {
		t.Errorf("cap = %d, want 536870912", got)
	}
	// The GC limit must sit below the cap: everything the Go heap does not
	// account for still has to fit under it.
	if limit := got / 100 * heapShare; limit >= got {
		t.Errorf("gc limit %d leaves no headroom under the cap %d", limit, got)
	}
}

// On a host the cap is the systemd unit's, in the unit's own cgroup: the root
// cgroup has no memory.max at all.
func TestTheCapOfTheProcessOwnCgroupIsRead(t *testing.T) {
	const unit = "system.slice/hexcovery-agent.service"
	for name, c := range map[string]struct{ file, self string }{
		"cgroup v2": {unit + "/memory.max", "0::/" + unit + "\n"},
		"cgroup v1": {"memory/" + unit + "/memory.limit_in_bytes",
			"12:cpu,cpuacct:/elsewhere\n5:memory:/" + unit + "\n0::/" + unit + "\n"},
	} {
		root := t.TempDir()
		writeCap(t, root, c.file, "536870912")

		if got, ok := cgroupLimit(root, c.self); !ok || got != 536870912 {
			t.Errorf("%s: cap = %d, %v, want 536870912", name, got, ok)
		}
	}
}

// A container that shares the host's cgroup namespace reads the host's path,
// which its own /sys/fs/cgroup does not have: its cap is at the root.
func TestAPathOutsideTheMountFallsBackToTheRoot(t *testing.T) {
	root := t.TempDir()
	writeCap(t, root, "memory/memory.limit_in_bytes", "268435456")

	if got, ok := cgroupLimit(root, "5:memory:/docker/0123456789ab\n"); !ok || got != 268435456 {
		t.Errorf("cap = %d, %v, want 268435456", got, ok)
	}
}

func writeCap(t *testing.T, root, file, value string) {
	t.Helper()
	path := filepath.Join(root, file)
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(path, []byte(value+"\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
}
