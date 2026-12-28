package process

import (
	"testing"
	"time"

	"github.com/prometheus/procfs"
)

// The kernel hands PIDs out cyclically, so on a host that forks hard enough to
// wrap the PID space inside one scrape a dead process's PID is handed to a live
// one. Keyed on the PID alone the cache then reports a command line that
// process never ran — and keeps reporting it for as long as the process lives,
// because entries are only dropped when their PID dies.
func TestCmdlineCacheDistinguishesAReusedPID(t *testing.T) {
	c := &Collector{cmdlineCache: map[procKey]cachedCmdline{
		{pid: 1234, starttime: 100}: {cmdline: "/usr/bin/the-old-one"},
	}}

	same := &procData{pid: 1234, stat: procfs.ProcStat{Starttime: 100}}
	if got := c.cmdline(same); got != "/usr/bin/the-old-one" {
		t.Errorf("cmdline = %q, want the cached one", got)
	}
	// State D: the command line is not read, so only the cache could answer.
	reused := &procData{pid: 1234, stat: procfs.ProcStat{Starttime: 900, State: "D"}}
	if got := c.cmdline(reused); got != "" {
		t.Errorf("a reused PID returned the dead process's command line: %q", got)
	}
}

// Pruning walks the live processes to drop what died. Keyed on the PID alone
// it would keep a stale entry alive forever whenever the PID is reused —
// fixing the lookup while leaking the map.
func TestPruningDropsAnEntryWhoseProcessWasReplaced(t *testing.T) {
	c := &Collector{
		cmdlineCache: map[procKey]cachedCmdline{
			{pid: 1234, starttime: 100}: {cmdline: "the dead one"},
			{pid: 5678, starttime: 200}: {cmdline: "still alive"},
		},
		prevProc: map[procKey]procCPU{
			{pid: 1234, starttime: 100}: {},
			{pid: 5678, starttime: 200}: {},
		},
	}

	// 1234 now belongs to a process that started later; 5678 is untouched.
	live := []procData{
		{pid: 1234, stat: procfs.ProcStat{Starttime: 900}},
		{pid: 5678, stat: procfs.ProcStat{Starttime: 200}},
	}
	c.pruneCaches(live, time.Now())

	if _, ok := c.cmdlineCache[procKey{pid: 1234, starttime: 100}]; ok {
		t.Error("the entry of the replaced process survived pruning: the cache grows without bound")
	}
	if _, ok := c.cmdlineCache[procKey{pid: 5678, starttime: 200}]; !ok {
		t.Error("pruning dropped a live process's entry")
	}
	if len(c.prevProc) != 1 {
		t.Errorf("CPU ticks kept for %d processes, want only the live one", len(c.prevProc))
	}
}
