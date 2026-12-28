package host

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	"github.com/prometheus/procfs"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/hostroot"
	"github.com/hexcovery/agent/internal/safeconv"
)

// version holds the agent version string, set via SetVersion.
var version string

// SetVersion sets the agent version reported in host metrics.
func SetVersion(v string) {
	version = v
}

// Collector collects host-level metrics (CPU, memory, load, processes, uptime).
type Collector struct {
	sink      collector.Sink
	hostIDBin []byte
	host      string
	fs        procfs.FS

	// procRoot is the filesystem root for the raw /proc files that
	// prometheus/procfs does not expose through a typed accessor (vmstat
	// page-sum aggregates, snmp, sockstat, file-nr, entropy). Defaults to
	// "/proc"; tests point it at a fixture tree.
	procRoot string
	// netRoot holds the net/ directory read for snmp and sockstat; empty means
	// procRoot. Under a host root it is init's (<root>/proc/1): the container's
	// own /proc/net is the pod's network namespace, not the host's.
	netRoot string

	// Previous CPU stats for delta calculations
	prevCPU procfs.Stat
	prevTS  time.Time
}

// New creates a new host metrics collector reading the live /proc under
// hostRoot ("" for the agent's own, which on a host is the host's).
func New(sink collector.Sink, hostID uuid.UUID, hostname, hostRoot string) (*Collector, error) {
	procRoot := hostroot.Path(hostRoot, "proc")
	fs, err := procfs.NewFS(procRoot)
	if err != nil {
		return nil, fmt.Errorf("open procfs at %s: %w", procRoot, err)
	}
	c := newWithFS(sink, hostID, hostname, fs)
	c.procRoot = procRoot
	if hostRoot != "" {
		c.netRoot = filepath.Join(procRoot, "1")
	}
	return c, nil
}

func (c *Collector) netDir() string {
	if c.netRoot != "" {
		return c.netRoot
	}
	return c.procRoot
}

// newWithFS builds a collector over an arbitrary procfs root. Lets tests
// point at a fixture /proc tree (procfs.NewFS("testdata/proc")) and assert
// parsed values cross-platform, instead of smoke-testing the live host.
func newWithFS(sink collector.Sink, hostID uuid.UUID, hostname string, fs procfs.FS) *Collector {
	return &Collector{
		sink:      sink,
		hostIDBin: hostID[:],
		host:      hostname,
		fs:        fs,
		procRoot:  "/proc",
	}
}

// Name returns the collector name.
func (c *Collector) Name() string {
	return "host"
}

// hostMemory is /proc/meminfo in the bytes the proto columns expect. Only the
// procfs *Bytes variants are read: the bare fields (MemTotal, …) are KiB.
// HugePages_Total / HugePages_Free are plain counts.
type hostMemory struct {
	total, free, available, buffers, cached, slab uint64
	swapTotal, swapFree                           uint64
	dirty, writeback, mapped, shmem, committed    uint64
	hugepagesTotal, hugepagesFree                 uint64
}

func memoryFrom(m *procfs.Meminfo) hostMemory {
	return hostMemory{
		total:          derefU64(m.MemTotalBytes),
		free:           derefU64(m.MemFreeBytes),
		available:      derefU64(m.MemAvailableBytes),
		buffers:        derefU64(m.BuffersBytes),
		cached:         derefU64(m.CachedBytes),
		slab:           derefU64(m.SlabBytes),
		swapTotal:      derefU64(m.SwapTotalBytes),
		swapFree:       derefU64(m.SwapFreeBytes),
		dirty:          derefU64(m.DirtyBytes),
		writeback:      derefU64(m.WritebackBytes),
		mapped:         derefU64(m.MappedBytes),
		shmem:          derefU64(m.ShmemBytes),
		committed:      derefU64(m.CommittedASBytes),
		hugepagesTotal: derefU64(m.HugePagesTotal),
		hugepagesFree:  derefU64(m.HugePagesFree),
	}
}

func (m *hostMemory) used() uint64     { return m.total - min(m.total, m.free+m.buffers+m.cached) }
func (m *hostMemory) swapUsed() uint64 { return m.swapTotal - min(m.swapTotal, m.swapFree) }

// pctOf returns part as a percentage of total, 0 when total is 0.
func pctOf(part, total uint64) float32 {
	if total == 0 {
		return 0
	}
	return float32(part) / float32(total) * 100
}

// Collect gathers host metrics and sends them to the sink.
func (c *Collector) Collect(ctx context.Context) error {
	stat, err := c.fs.Stat()
	if err != nil {
		return fmt.Errorf("read /proc/stat: %w", err)
	}

	meminfo, err := c.fs.Meminfo()
	if err != nil {
		return fmt.Errorf("read /proc/meminfo: %w", err)
	}

	loadavg, err := c.fs.LoadAvg()
	if err != nil {
		return fmt.Errorf("read /proc/loadavg: %w", err)
	}

	now := time.Now()
	mem := memoryFrom(&meminfo)

	metric := &ingestpb.HostMetric{
		HostId:            c.hostIDBin,
		TimestampUnixNano: now.UnixNano(),
		Host:              c.host,

		// CPU (will calculate percentages if we have previous data)
		CpuCount: safeconv.U32(len(stat.CPU)),

		// Memory
		MemTotalBytes:     mem.total,
		MemUsedBytes:      mem.used(),
		MemUsedPct:        pctOf(mem.used(), mem.total),
		MemFreeBytes:      mem.free,
		MemAvailableBytes: mem.available,
		MemBuffersBytes:   mem.buffers,
		MemCachedBytes:    mem.cached,
		MemSlabBytes:      mem.slab,
		SwapTotalBytes:    mem.swapTotal,
		SwapUsedBytes:     mem.swapUsed(),
		SwapUsedPct:       pctOf(mem.swapUsed(), mem.swapTotal),
		SwapFreeBytes:     mem.swapFree,

		// Memory extras
		MemDirtyBytes:     mem.dirty,
		MemWritebackBytes: mem.writeback,
		MemMappedBytes:    mem.mapped,
		MemShmemBytes:     mem.shmem,
		MemCommittedBytes: mem.committed,
		HugepagesTotal:    mem.hugepagesTotal,
		HugepagesFree:     mem.hugepagesFree,

		// Load
		Load1:  float32(loadavg.Load1),
		Load5:  float32(loadavg.Load5),
		Load15: float32(loadavg.Load15),

		// Processes — current counts. procs_total is the number of process
		// entries currently in /proc, NOT stat.ProcessCreated (which is the
		// cumulative fork() count since boot and rapidly grows useless).
		ProcsRunning: safeconv.U32(stat.ProcessesRunning),
		ProcsBlocked: safeconv.U32(stat.ProcessesBlocked),
		ProcsTotal:   currentProcessCount(c.fs),

		// System
		ContextSwitches: stat.ContextSwitches,
		Interrupts:      stat.IRQTotal,
		AgentVersion:    version,

		// System extras (/proc/stat). ProcessCreated is the cumulative
		// fork() count (the "processes" line); BootTime is btime, in seconds.
		Forks:            stat.ProcessCreated,
		BootTimeUnixNano: safeconv.I64(stat.BootTime) * int64(time.Second),
	}

	// vmstat / snmp / sockstat / file-nr / entropy come from raw /proc files
	// that procfs doesn't expose through a typed accessor. Each helper is
	// best-effort: a missing or malformed file leaves its fields absent rather
	// than failing the whole collect.
	c.populateVmstat(metric)
	c.populateNetSummary(metric)
	c.populateFileFD(metric)
	c.populateEntropy(metric)

	// Calculate uptime from boot time
	if stat.BootTime > 0 {
		// Clamped, so a clock that jumped backward reports no uptime rather
		// than eighteen quintillion seconds.
		metric.UptimeSeconds = safeconv.U64(now.Unix() - safeconv.I64(stat.BootTime))
	}

	c.applyCPUPercentages(metric, &stat)

	// Store current stats for next delta
	c.prevCPU = stat
	c.prevTS = now

	c.sink.Send(&collector.Message{
		Hosts: []*ingestpb.HostMetric{metric},
	})

	return nil
}

// applyCPUPercentages fills the aggregate and per-core CPU percentages from
// the delta since the previous sample; the first sample has no delta and
// leaves them absent.
func (c *Collector) applyCPUPercentages(metric *ingestpb.HostMetric, stat *procfs.Stat) {
	if c.prevTS.IsZero() {
		return
	}
	if pct, ok := cpuPercentages(&c.prevCPU.CPUTotal, &stat.CPUTotal); ok {
		metric.CpuUserPct = &pct.user
		metric.CpuSystemPct = &pct.system
		metric.CpuIdlePct = &pct.idle
		metric.CpuIowaitPct = &pct.iowait
		metric.CpuStealPct = &pct.steal
		metric.CpuNicePct = &pct.nice
		metric.CpuIrqPct = &pct.irq
		metric.CpuSoftirqPct = &pct.softirq
		metric.CpuGuestPct = &pct.guest
		metric.CpuUsedPct = &pct.used
	}

	// Per-core breakdown: each mode is a slice ordered 0..N-1 (same index
	// across all slices = the same core) so the dashboard renders CPU0, CPU1,
	// … by array index.
	c.populatePerCore(metric, stat)
}

type cpuPct struct {
	user, system, idle, iowait, steal, nice, irq, softirq, guest, used float32
}

// cpuPercentages is how the CPU time between two samples was spent, 0..100
// whatever the number of cores. used is all of it but idle. Guest time is
// already counted inside user, so it stays out of the total. False when no CPU time passed in between.
func cpuPercentages(prev, curr *procfs.CPUStat) (cpuPct, bool) {
	d := func(p, c float64) float64 { return max(c-p, 0) }
	user, nice := d(prev.User, curr.User), d(prev.Nice, curr.Nice)
	system, irq, softirq := d(prev.System, curr.System), d(prev.IRQ, curr.IRQ), d(prev.SoftIRQ, curr.SoftIRQ)
	iowait, steal, idle := d(prev.Iowait, curr.Iowait), d(prev.Steal, curr.Steal), d(prev.Idle, curr.Idle)
	used := user + nice + system + irq + softirq + iowait + steal
	total := used + idle
	if total <= 0 {
		return cpuPct{}, false
	}
	pct := func(v float64) float32 { return float32(v / total * 100) }
	return cpuPct{
		user: pct(user), system: pct(system), idle: pct(idle), iowait: pct(iowait), steal: pct(steal),
		nice: pct(nice), irq: pct(irq), softirq: pct(softirq), guest: pct(d(prev.Guest, curr.Guest)), used: pct(used),
	}, true
}

// currentProcessCount returns the count of process entries currently in
// /proc, nil when it cannot be listed.
func currentProcessCount(fs procfs.FS) *uint32 {
	procs, err := fs.AllProcs()
	if err != nil {
		return nil
	}
	return new(safeconv.U32(len(procs)))
}

// counter is a figure read by name from a /proc file, nil when the file has none.
func counter(kv map[string]uint64, key string) *uint64 {
	if v, ok := kv[key]; ok {
		return &v
	}
	return nil
}

func gauge(kv map[string]uint64, key string) *uint32 {
	if v, ok := kv[key]; ok {
		return new(safeconv.U32(v))
	}
	return nil
}

// sumByPrefix adds up the figures whose name starts with prefix, nil when none does.
func sumByPrefix(kv map[string]uint64, prefix string) *uint64 {
	var sum *uint64
	for k, v := range kv {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if sum == nil {
			sum = new(uint64)
		}
		*sum += v
	}
	return sum
}

// derefU64 returns *p or 0 when the pointer is nil. procfs uses *uint64 for
// optional meminfo fields; nil means the kernel didn't expose that line.
func derefU64(p *uint64) uint64 {
	if p == nil {
		return 0
	}
	return *p
}

// populatePerCore fills the per-core CPU breakdown slices. Each slice is
// ordered 0..N-1 and shares its index with the others (index = core number); a
// core that is offline stays at 0. With a core that was not there in the
// previous sample, all slices stay nil until the next one.
func (c *Collector) populatePerCore(metric *ingestpb.HostMetric, stat *procfs.Stat) {
	var n int64
	for core := range stat.CPU {
		n = max(n, core+1)
	}
	if n == 0 {
		return
	}

	user := make([]float32, n)
	system := make([]float32, n)
	idle := make([]float32, n)
	iowait := make([]float32, n)
	irq := make([]float32, n)
	softirq := make([]float32, n)
	steal := make([]float32, n)
	nice := make([]float32, n)
	guest := make([]float32, n)
	used := make([]float32, n)

	for i, curr := range stat.CPU {
		prev, ok := c.prevCPU.CPU[i]
		if !ok {
			return
		}
		pct, _ := cpuPercentages(&prev, &curr)
		user[i], system[i], idle[i], iowait[i], irq[i] = pct.user, pct.system, pct.idle, pct.iowait, pct.irq
		softirq[i], steal[i], nice[i], guest[i], used[i] = pct.softirq, pct.steal, pct.nice, pct.guest, pct.used
	}

	metric.CpuCoreUserPct = user
	metric.CpuCoreSystemPct = system
	metric.CpuCoreIdlePct = idle
	metric.CpuCoreIowaitPct = iowait
	metric.CpuCoreIrqPct = irq
	metric.CpuCoreSoftirqPct = softirq
	metric.CpuCoreStealPct = steal
	metric.CpuCoreNicePct = nice
	metric.CpuCoreGuestPct = guest
	metric.CpuCoreUsedPct = used
}

// readProcKV reads a whitespace-separated "key value" file (vmstat shape) into
// a map. Returns an empty map on any read error so callers stay best-effort.
func (c *Collector) readProcKV(parts ...string) map[string]uint64 {
	out := map[string]uint64{}
	//#nosec G304 -- procRoot is operator-controlled, parts are fixed literals
	f, err := os.Open(filepath.Clean(filepath.Join(append([]string{c.procRoot}, parts...)...)))
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		if v, err := strconv.ParseUint(fields[1], 10, 64); err == nil {
			out[fields[0]] = v
		}
	}
	return out
}

// populateVmstat fills the vmstat-derived counters. pgscan_* / pgsteal_* are
// summed across all their per-zone variants (pgscan_kswapd, pgscan_direct, …).
func (c *Collector) populateVmstat(metric *ingestpb.HostMetric) {
	vm := c.readProcKV("vmstat")
	metric.PageFaults = counter(vm, "pgfault")
	metric.PageMajorFaults = counter(vm, "pgmajfault")
	metric.SwapInPages = counter(vm, "pswpin")
	metric.SwapOutPages = counter(vm, "pswpout")
	metric.PagesScanned = sumByPrefix(vm, "pgscan_")
	metric.PagesStolen = sumByPrefix(vm, "pgsteal_")
}

// populateNetSummary fills the TCP/UDP/socket gauges and counters from
// /proc/net/snmp (Tcp: line) and /proc/net/sockstat.
func (c *Collector) populateNetSummary(metric *ingestpb.HostMetric) {
	c.populateSNMP(metric)
	c.populateSockstat(metric)
}

// populateSNMP parses the paired "Tcp:" header/value lines of /proc/net/snmp.
func (c *Collector) populateSNMP(metric *ingestpb.HostMetric) {
	//#nosec G304 -- procRoot operator-controlled, path is a fixed literal
	f, err := os.Open(filepath.Clean(filepath.Join(c.netDir(), "net", "snmp")))
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	var header, values []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "Tcp:") {
			continue
		}
		fields := strings.Fields(line)
		if header == nil {
			header = fields // first "Tcp:" line is the column names
		} else {
			values = fields // second is the values
			break
		}
	}
	if header == nil || values == nil || len(header) != len(values) {
		return
	}

	tcp := map[string]uint64{}
	for i := 1; i < len(header); i++ { // skip the "Tcp:" label at index 0
		if v, err := strconv.ParseUint(values[i], 10, 64); err == nil {
			tcp[header[i]] = v
		}
	}
	metric.TcpEstablished = gauge(tcp, "CurrEstab")
	metric.TcpActiveOpens = counter(tcp, "ActiveOpens")
	metric.TcpPassiveOpens = counter(tcp, "PassiveOpens")
	metric.TcpRetransSegs = counter(tcp, "RetransSegs")
	metric.TcpInErrs = counter(tcp, "InErrs")
}

// populateSockstat parses /proc/net/sockstat, whose lines look like
// "TCP: inuse 5 orphan 0 tw 2 alloc 8 mem 1" and "sockets: used 120".
func (c *Collector) populateSockstat(metric *ingestpb.HostMetric) {
	//#nosec G304 -- procRoot operator-controlled, path is a fixed literal
	f, err := os.Open(filepath.Clean(filepath.Join(c.netDir(), "net", "sockstat")))
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		// kv pairs follow the "Label:" prefix at index 0.
		kv := sockstatPairs(fields[1:])
		switch fields[0] {
		case "TCP:":
			metric.TcpInUse = gauge(kv, "inuse")
			metric.TcpTimeWait = gauge(kv, "tw")
		case "UDP:":
			metric.UdpInUse = gauge(kv, "inuse")
		case "sockets:":
			metric.SocketsUsed = gauge(kv, "used")
		}
	}
}

// sockstatPairs turns ["inuse","5","tw","2"] into {"inuse":5,"tw":2}.
func sockstatPairs(fields []string) map[string]uint64 {
	out := map[string]uint64{}
	for i := 0; i+1 < len(fields); i += 2 {
		if v, err := strconv.ParseUint(fields[i+1], 10, 64); err == nil {
			out[fields[i]] = v
		}
	}
	return out
}

// populateFileFD reads /proc/sys/fs/file-nr — "allocated  free  max" — and
// keeps the first (allocated) and third (max) numbers.
func (c *Collector) populateFileFD(metric *ingestpb.HostMetric) {
	//#nosec G304 -- procRoot operator-controlled, path is a fixed literal
	data, err := os.ReadFile(filepath.Clean(filepath.Join(c.procRoot, "sys", "fs", "file-nr")))
	if err != nil {
		return
	}
	fields := strings.Fields(string(data))
	if len(fields) < 3 {
		return
	}
	if v, err := strconv.ParseUint(fields[0], 10, 64); err == nil {
		metric.FdAllocated = &v
	}
	if v, err := strconv.ParseUint(fields[2], 10, 64); err == nil {
		metric.FdMax = &v
	}
}

// populateEntropy reads /proc/sys/kernel/random/entropy_avail (a single int).
func (c *Collector) populateEntropy(metric *ingestpb.HostMetric) {
	//#nosec G304 -- procRoot operator-controlled, path is a fixed literal
	data, err := os.ReadFile(filepath.Clean(filepath.Join(c.procRoot, "sys", "kernel", "random", "entropy_avail")))
	if err != nil {
		return
	}
	if v, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 32); err == nil {
		metric.EntropyAvail = new(safeconv.U32(v))
	}
}
