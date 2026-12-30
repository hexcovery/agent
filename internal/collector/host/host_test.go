package host

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/procfs"

	ingestpb "github.com/hexcovery/api/ingest/v1"

	"github.com/hexcovery/agent/internal/collector/collectortest"
)

// TestCollector is the live-host smoke test: two collections against the
// real /proc, asserting only what any Linux host guarantees.
func TestCollector(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Skipping test on non-Linux OS")
	}

	sink := &collectortest.Sink{}
	col, err := New(sink, uuid.New(), "test-host", "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	host := collectHost(t, col, sink, 1)
	assertLiveHostFields(t, host)

	// CPU percentages exist only from the second sample on; on an idle host
	// they can be tiny, so only their sign is checked.
	waitForCPUTime(t, col)
	host2 := collectHost(t, col, sink, 2)
	if host2.CpuUserPct == nil || *host2.CpuUserPct < 0 {
		t.Errorf("CpuUserPct = %v, want >= 0", host2.CpuUserPct)
	}
}

// waitForCPUTime returns once /proc/stat has moved since the last collection.
// It counts in ticks of 10 ms: two collections within one have no percentages.
func waitForCPUTime(t *testing.T, col *Collector) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		stat, err := col.fs.Stat()
		if err != nil {
			t.Fatalf("read /proc/stat: %v", err)
		}
		if _, ok := cpuPercentages(&col.prevCPU.CPUTotal, &stat.CPUTotal); ok {
			return
		}
	}
	t.Fatal("no CPU time passed in 5 s")
}

// collectHost runs one collection and returns the host metric of the latest
// message, checking wantMsgs messages have been sent in total.
func collectHost(t *testing.T, col *Collector, sink *collectortest.Sink, wantMsgs int) *ingestpb.HostMetric {
	t.Helper()
	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	msgs := sink.Messages()
	if len(msgs) != wantMsgs {
		t.Fatalf("len(messages) = %d, want %d", len(msgs), wantMsgs)
	}
	last := msgs[wantMsgs-1]
	if len(last.Hosts) != 1 {
		t.Fatalf("len(Hosts) = %d, want 1", len(last.Hosts))
	}
	return last.Hosts[0]
}

func assertLiveHostFields(t *testing.T, host *ingestpb.HostMetric) {
	t.Helper()
	if host.Host == "" {
		t.Errorf("Host is empty")
	}
	if len(host.HostId) == 0 {
		t.Errorf("HostId is empty")
	}
	if host.TimestampUnixNano == 0 {
		t.Errorf("TimestampUnixNano is zero")
	}
	if host.CpuCount == 0 {
		t.Errorf("CpuCount is zero")
	}
	if host.MemTotalBytes == 0 {
		t.Errorf("MemTotalBytes is zero")
	}
	if host.MemAvailableBytes == 0 {
		t.Errorf("MemAvailableBytes is zero")
	}
	// Load can be 0 on an idle host; only the sign is checked.
	if host.Load1 < 0 {
		t.Errorf("Load1 = %f, want >= 0", host.Load1)
	}
}

// TestApplyCPUPercentages: the first sample has no delta and leaves every
// percentage absent; the second reads each mode's share of the CPU time spent
// in between. Guest time is already inside user, so eight modes share it.
func TestApplyCPUPercentages(t *testing.T) {
	mkCPU := func(base float64) procfs.CPUStat {
		return procfs.CPUStat{
			User: base, System: base, Idle: base, Iowait: base,
			IRQ: base, SoftIRQ: base, Steal: base, Nice: base, Guest: base,
		}
	}
	now := time.Unix(1001, 0)
	stat := procfs.Stat{CPUTotal: mkCPU(11)}
	c := &Collector{}

	metric := &ingestpb.HostMetric{}
	c.applyCPUPercentages(metric, &stat)
	if metric.CpuUserPct != nil || metric.CpuIdlePct != nil || metric.CpuUsedPct != nil {
		t.Fatalf("first sample computed percentages: user %v idle %v used %v", metric.CpuUserPct, metric.CpuIdlePct, metric.CpuUsedPct)
	}

	c.prevTS = now.Add(-time.Second)
	c.prevCPU = procfs.Stat{CPUTotal: mkCPU(10)}
	c.applyCPUPercentages(metric, &stat)
	modes := map[string]*float32{
		"user": metric.CpuUserPct, "system": metric.CpuSystemPct, "idle": metric.CpuIdlePct,
		"iowait": metric.CpuIowaitPct, "steal": metric.CpuStealPct, "nice": metric.CpuNicePct,
		"irq": metric.CpuIrqPct, "softirq": metric.CpuSoftirqPct, "guest": metric.CpuGuestPct,
	}
	for name, v := range modes {
		if v == nil || *v != 12.5 {
			t.Errorf("%s = %v, want 12.5", name, v)
		}
	}

	// Two samples with no CPU time in between measure nothing either.
	metric = &ingestpb.HostMetric{}
	c.prevCPU = stat
	c.applyCPUPercentages(metric, &stat)
	if metric.CpuUsedPct != nil || metric.CpuIdlePct != nil {
		t.Errorf("no elapsed time: used %v idle %v, want both absent", metric.CpuUsedPct, metric.CpuIdlePct)
	}
}

// A file of /proc that cannot be read, or lacks a line, leaves its figures
// absent; the others are still measured.
func TestCollect_UnreadableSourcesAreAbsent(t *testing.T) {
	fs, err := procfs.NewFS("testdata/proc")
	if err != nil {
		t.Fatal(err)
	}
	sink := &collectortest.Sink{}
	col := newWithFS(sink, uuid.New(), "h", fs)
	col.procRoot = t.TempDir()
	h := collectHost(t, col, sink, 1)
	for name, absent := range map[string]bool{
		"page_faults": h.PageFaults == nil, "page_major_faults": h.PageMajorFaults == nil,
		"swap_in_pages": h.SwapInPages == nil, "swap_out_pages": h.SwapOutPages == nil,
		"pages_scanned": h.PagesScanned == nil, "pages_stolen": h.PagesStolen == nil,
		"tcp_in_use": h.TcpInUse == nil, "tcp_established": h.TcpEstablished == nil, "tcp_time_wait": h.TcpTimeWait == nil,
		"tcp_active_opens": h.TcpActiveOpens == nil, "tcp_passive_opens": h.TcpPassiveOpens == nil,
		"tcp_retrans_segs": h.TcpRetransSegs == nil, "tcp_in_errs": h.TcpInErrs == nil,
		"udp_in_use": h.UdpInUse == nil, "sockets_used": h.SocketsUsed == nil,
		"fd_allocated": h.FdAllocated == nil, "fd_max": h.FdMax == nil, "entropy_avail": h.EntropyAvail == nil,
	} {
		if !absent {
			t.Errorf("%s is sent without its source", name)
		}
	}
	if h.ProcsTotal == nil || *h.ProcsTotal != 2 {
		t.Errorf("procs_total = %v, want 2", h.ProcsTotal)
	}

	if err := os.WriteFile(filepath.Join(col.procRoot, "vmstat"), []byte("pgfault 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h = collectHost(t, col, sink, 2)
	if h.PageFaults == nil || *h.PageFaults != 0 {
		t.Errorf("page_faults = %v, want a measured 0", h.PageFaults)
	}
	if h.PageMajorFaults != nil || h.PagesScanned != nil {
		t.Errorf("page_major_faults = %v, pages_scanned = %v, want both absent: vmstat has no such line", h.PageMajorFaults, h.PagesScanned)
	}
}

// cpu_used_pct is non-idle time (user+nice,
// system+irq+softirq, iowait, steal) over all time, 0..100 whatever the core
// count. Guest time is already inside user and stays out of the total.
func TestCPUUsedPct(t *testing.T) {
	prev := procfs.CPUStat{User: 100, Nice: 0, System: 50, IRQ: 10, SoftIRQ: 10, Iowait: 30, Steal: 0, Idle: 800, Guest: 5}
	curr := procfs.CPUStat{User: 110, Nice: 0, System: 55, IRQ: 11, SoftIRQ: 11, Iowait: 33, Steal: 0, Idle: 880, Guest: 7}
	// non-idle 10+5+1+1+3 = 20 over a total of 100
	if got, _ := cpuPercentages(&prev, &curr); got.used < 19.99 || got.used > 20.01 {
		t.Errorf("used = %f, want 20", got.used)
	}
	if _, ok := cpuPercentages(&curr, &curr); ok {
		t.Error("no elapsed time gave percentages")
	}
	// A steal counter that goes backwards (paravirtualized migrations) counts as 0.
	back := curr
	back.Steal = -10
	if got, _ := cpuPercentages(&prev, &back); got.used < 19.99 || got.used > 20.01 {
		t.Errorf("steal going backwards = %f, want 20", got.used)
	}
}

// Every figure is 0..100 of the whole machine, whatever the number of cores.
func TestApplyCPUPercentages_NotSummedOverCores(t *testing.T) {
	now := time.Unix(1001, 0)
	c := &Collector{prevTS: now.Add(-time.Second)}
	c.prevCPU = procfs.Stat{CPUTotal: procfs.CPUStat{User: 0, Idle: 0}}
	stat := procfs.Stat{CPUTotal: procfs.CPUStat{User: 3, Idle: 1}} // 4 cores, 3 busy
	metric := &ingestpb.HostMetric{}
	c.applyCPUPercentages(metric, &stat)
	if got := metric.GetCpuUsedPct(); got < 74.99 || got > 75.01 {
		t.Errorf("CpuUsedPct = %f, want 75", got)
	}
	if metric.GetCpuUserPct() != 75 || metric.GetCpuIdlePct() != 25 {
		t.Errorf("user = %f, idle = %f; want 75 and 25", metric.GetCpuUserPct(), metric.GetCpuIdlePct())
	}
}

func TestPctOf(t *testing.T) {
	if got := pctOf(1, 0); got != 0 {
		t.Errorf("pctOf(1, 0) = %f, want 0 (no total, no percentage)", got)
	}
	if got := pctOf(1, 4); got != 25 {
		t.Errorf("pctOf(1, 4) = %f, want 25", got)
	}
}

// The parts of /proc/meminfo are read one after the other and need not add up:
// used memory is then 0, not the eighteen exabytes of a wrapped subtraction.
func TestHostMemory_UsedNeverWraps(t *testing.T) {
	m := hostMemory{total: 100, free: 60, buffers: 10, cached: 40, swapTotal: 5, swapFree: 6}
	if m.used() != 0 || m.swapUsed() != 0 {
		t.Errorf("used = %d, swap used = %d, want 0 and 0", m.used(), m.swapUsed())
	}
	m = hostMemory{total: 100, free: 20, buffers: 10, cached: 30, swapTotal: 5, swapFree: 3}
	if m.used() != 40 || m.swapUsed() != 2 {
		t.Errorf("used = %d, swap used = %d, want 40 and 2", m.used(), m.swapUsed())
	}
}

// In a container the host's /proc is mounted under a root, and /proc/net there
// is the agent's own network namespace: the host's sockets are read through
// init's, <root>/proc/1/net.
func TestNew_HostRootReadsTheHostNetworkNamespace(t *testing.T) {
	abs, err := filepath.Abs("testdata/proc")
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	if err = os.Symlink(abs, filepath.Join(root, "proc")); err != nil {
		t.Fatal(err)
	}
	sink := &collectortest.Sink{}
	col, err := New(sink, uuid.New(), "node-a", root)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	h := sink.Messages()[0].Hosts[0]
	if h.GetTcpEstablished() != 977 {
		t.Errorf("TcpEstablished = %d, want 977 from <root>/proc/1/net/snmp", h.GetTcpEstablished())
	}
	if h.CpuCount != 2 {
		t.Errorf("CpuCount = %d, want 2 from <root>/proc/stat", h.CpuCount)
	}
}

func TestNew_MissingHostRootNamesIt(t *testing.T) {
	root := filepath.Join(t.TempDir(), "absent")
	if _, err := New(&collectortest.Sink{}, uuid.New(), "n", root); err == nil || !strings.Contains(err.Error(), root) {
		t.Fatalf("New = %v, want an error naming %s", err, root)
	}
}

// TestCollector_Fixtures parses a fixture /proc tree and asserts the exact
// values land in the emitted HostMetric — cross-platform (no live /proc),
// covering the parsing the live-host smoke test above can't pin down.
func TestCollector_Fixtures(t *testing.T) {
	fs, err := procfs.NewFS("testdata/proc")
	if err != nil {
		t.Fatalf("open fixture procfs: %v", err)
	}
	sink := &collectortest.Sink{}
	col := newWithFS(sink, uuid.New(), "fixture-host", fs)
	// Point the raw-file reads (vmstat / snmp / sockstat / file-nr / entropy)
	// at the same fixture tree the procfs FS uses.
	col.procRoot = "testdata/proc"

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	msgs := sink.Messages()
	if len(msgs) != 1 || len(msgs[0].Hosts) != 1 {
		t.Fatalf("expected 1 host metric, got %+v", msgs)
	}
	h := msgs[0].Hosts[0]

	const kb = 1024 // procfs returns meminfo values already in bytes
	checks := []struct {
		name string
		got  uint64
		want uint64
	}{
		{"CpuCount", uint64(h.CpuCount), 2},
		{"MemTotalBytes", h.MemTotalBytes, 16384000 * kb},
		{"MemFreeBytes", h.MemFreeBytes, 4096000 * kb},
		{"MemAvailableBytes", h.MemAvailableBytes, 8192000 * kb},
		// used = total - free - buffers - cached
		{"MemUsedBytes", h.MemUsedBytes, (16384000 - 4096000 - 512000 - 2048000) * kb},
		{"SwapTotalBytes", h.SwapTotalBytes, 2048000 * kb},
		{"ProcsRunning", uint64(h.ProcsRunning), 3},
		{"ProcsBlocked", uint64(h.ProcsBlocked), 1},
		{"ProcsTotal", uint64(h.GetProcsTotal()), 2}, // two /proc/<pid> dirs in the fixture
		{"ContextSwitches", h.ContextSwitches, 123456},
		{"Interrupts", h.Interrupts, 987654},

		// System extras (/proc/stat).
		{"Forks", h.Forks, 99999},
		{"BootTimeUnixNano", uint64(h.BootTimeUnixNano), 1700000000 * 1e9},

		// vmstat (pgscan/pgsteal are summed across their per-zone variants).
		{"PageFaults", h.GetPageFaults(), 5000000},
		{"PageMajorFaults", h.GetPageMajorFaults(), 1200},
		{"SwapInPages", h.GetSwapInPages(), 300},
		{"SwapOutPages", h.GetSwapOutPages(), 450},
		{"PagesScanned", h.GetPagesScanned(), 300}, // 100 (kswapd) + 200 (direct)
		{"PagesStolen", h.GetPagesStolen(), 120},   // 50 + 70

		// snmp Tcp: line.
		{"TcpEstablished", uint64(h.GetTcpEstablished()), 42},
		{"TcpActiveOpens", h.GetTcpActiveOpens(), 5000},
		{"TcpPassiveOpens", h.GetTcpPassiveOpens(), 3000},
		{"TcpRetransSegs", h.GetTcpRetransSegs(), 150},
		{"TcpInErrs", h.GetTcpInErrs(), 7},

		// sockstat.
		{"TcpInUse", uint64(h.GetTcpInUse()), 18},
		{"TcpTimeWait", uint64(h.GetTcpTimeWait()), 9},
		{"UdpInUse", uint64(h.GetUdpInUse()), 6},
		{"SocketsUsed", uint64(h.GetSocketsUsed()), 250},

		// file-nr (allocated, _, max) + entropy.
		{"FdAllocated", h.GetFdAllocated(), 1280},
		{"FdMax", h.GetFdMax(), 1000000},
		{"EntropyAvail", uint64(h.GetEntropyAvail()), 3072},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}

	if h.Load1 != 0.5 || h.Load5 != 1.0 || h.Load15 != 1.5 {
		t.Errorf("load = %v/%v/%v, want 0.5/1.0/1.5", h.Load1, h.Load5, h.Load15)
	}
	// Host name is passed through; HostId is the marshaled UUID.
	if h.Host != "fixture-host" {
		t.Errorf("Host = %q, want fixture-host", h.Host)
	}
}

// TestPopulatePerCore asserts that the per-core breakdown produces one value
// per core in every mode slice: the mode's share of the core's own time. Every
// mode advances by 1s, and eight of them share the core (guest is inside user).
func TestPopulatePerCore(t *testing.T) {
	mkCPU := func(base float64) procfs.CPUStat {
		return procfs.CPUStat{
			User: base, System: base, Idle: base, Iowait: base,
			IRQ: base, SoftIRQ: base, Steal: base, Nice: base, Guest: base,
		}
	}

	c := &Collector{}
	c.prevCPU = procfs.Stat{CPU: map[int64]procfs.CPUStat{
		0: mkCPU(10), 1: mkCPU(20),
	}}
	curr := procfs.Stat{CPU: map[int64]procfs.CPUStat{
		0: mkCPU(11), 1: mkCPU(21),
	}}

	metric := &ingestpb.HostMetric{}
	c.populatePerCore(metric, &curr)

	slices := map[string][]float32{
		"user": metric.CpuCoreUserPct, "system": metric.CpuCoreSystemPct,
		"idle": metric.CpuCoreIdlePct, "iowait": metric.CpuCoreIowaitPct,
		"irq": metric.CpuCoreIrqPct, "softirq": metric.CpuCoreSoftirqPct,
		"steal": metric.CpuCoreStealPct, "nice": metric.CpuCoreNicePct,
		"guest": metric.CpuCoreGuestPct,
	}
	for name, s := range slices {
		if len(s) != 2 {
			t.Errorf("%s slice len = %d, want 2", name, len(s))
			continue
		}
		for core, v := range s {
			if v != 12.5 {
				t.Errorf("%s[%d] = %f, want 12.5", name, core, v)
			}
		}
	}
	if len(metric.CpuCoreUsedPct) != 2 {
		t.Fatalf("used slice len = %d, want 2", len(metric.CpuCoreUsedPct))
	}
	for core, v := range metric.CpuCoreUsedPct {
		if v < 87.49 || v > 87.51 {
			t.Errorf("used[%d] = %f, want 87.5", core, v)
		}
	}
}

// A core that is offline (SMT off leaves 1, 3, 5… out) keeps its place at 0, so
// the others stay at their own number.
func TestPopulatePerCore_OfflineCore(t *testing.T) {
	c := &Collector{}
	c.prevCPU = procfs.Stat{CPU: map[int64]procfs.CPUStat{0: {}, 1: {}, 2: {}}}
	curr := procfs.Stat{CPU: map[int64]procfs.CPUStat{0: {User: 1}, 2: {User: 1, Idle: 1}}}

	metric := &ingestpb.HostMetric{}
	c.populatePerCore(metric, &curr)

	if want := []float32{100, 0, 50}; !slices.Equal(metric.CpuCoreUserPct, want) {
		t.Errorf("user per core = %v, want %v", metric.CpuCoreUserPct, want)
	}
}

// A core that has just come online has no previous sample: nothing per core
// until the next one.
func TestPopulatePerCore_NewCore(t *testing.T) {
	c := &Collector{}
	c.prevCPU = procfs.Stat{CPU: map[int64]procfs.CPUStat{0: {}}}
	curr := procfs.Stat{CPU: map[int64]procfs.CPUStat{0: {User: 1}, 1: {User: 1}}}

	metric := &ingestpb.HostMetric{}
	c.populatePerCore(metric, &curr)

	if metric.CpuCoreUserPct != nil {
		t.Errorf("user per core = %v, want none", metric.CpuCoreUserPct)
	}
}

func TestCollectorName(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Skipping test on non-Linux OS")
	}

	sink := &collectortest.Sink{}
	col, err := New(sink, uuid.New(), "test-host", "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if col.Name() != "host" {
		t.Errorf("Name() = %s, want host", col.Name())
	}
}
