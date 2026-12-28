package process

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"os/user"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	"github.com/prometheus/procfs"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/safeconv"
)

// Collector collects process metrics.
type Collector struct {
	sink      collector.Sink
	hostIDBin []byte
	host      string
	fs        procfs.FS

	mode string
	topN int
	// scrub hides secret-looking argument values; nil ships raw command lines.
	scrub *Scrubber

	// CPU delta calculations: previous per-process tick counts and the
	// timestamp the previous snapshot was taken at.
	cpuMu    sync.Mutex
	prevProc map[procKey]procCPU
	prevTime time.Time

	// uidCache memoizes UID → username to avoid hitting /etc/passwd every collect.
	uidMu    sync.RWMutex
	uidCache map[uint64]string

	// cmdlineCache memoizes a process's cmdline (it rarely changes for a
	// long-running one). Keyed on the start time as well as the PID: the kernel
	// hands PIDs out cyclically, so a host that wraps the PID space inside one
	// scrape would otherwise report a dead process's command line for a live
	// one — and keep reporting it, since entries are dropped only when the PID
	// itself goes away.
	cmdlineMu    sync.RWMutex
	cmdlineCache map[procKey]cachedCmdline

	// bootTime is /proc/stat's btime cached with a stochastic refresh —
	// see bootTimeCache for the policy. Reading it on every Collect is
	// cheap, but a single cached uint64 sidesteps even that and keeps
	// the "missing" semantic explicit (cache holds 0 until the first
	// successful read).
	bootTime *bootTimeCache
}

// procCPU holds previous CPU stats for a process.
type procCPU struct {
	utime uint64
	stime uint64
}

// cachedCmdline is a command line and the name the process had with it: execve
// changes both, and neither the PID nor the start time.
type cachedCmdline struct{ comm, cmdline string }

// procKey identifies one process across scrapes.
type procKey struct {
	pid       int
	starttime uint64
}

func keyOf(p *procData) procKey { return procKey{pid: p.pid, starttime: p.stat.Starttime} }

// procData carries one collected process's data through the pipeline.
type procData struct {
	proc         procfs.Proc
	pid          int
	stat         procfs.ProcStat
	status       procfs.ProcStatus
	io           *procfs.ProcIO // nil when not readable
	cpuUserPct   float32
	cpuSystemPct float32
	cpuPct       float32 // user + system; what top-N ranks on
}

// memoryFields holds the per-process memory values we ship via the proto.
//
// Units: procfs returns Status.VmRSS / VmSize / VmData / RssShmem already in
// BYTES (it multiplies the kB value of /proc/[pid]/status itself), so they are
// stored as-is. Meminfo.MemTotal, from the same library, is in kB while
// MemTotalBytes is bytes: the percentage compares bytes to bytes, so callers
// pass MemTotalBytes here.
type memoryFields struct {
	rssBytes    uint64
	vmsBytes    uint64
	dataBytes   uint64
	sharedBytes uint64
	rssPct      float32
}

// status is taken by pointer — procfs.ProcStatus is ~300 bytes, big
// enough that gocritic's hugeParam check trips when it's passed by
// value, and the caller already has the struct addressable.
func computeMemoryFields(status *procfs.ProcStatus, memTotalBytes uint64) memoryFields {
	var rssPct float32
	if status.VmRSS > 0 && memTotalBytes > 0 {
		rssPct = float32(status.VmRSS) / float32(memTotalBytes) * 100
	}
	return memoryFields{
		rssBytes:    status.VmRSS,
		vmsBytes:    status.VmSize,
		dataBytes:   status.VmData,
		sharedBytes: status.RssShmem,
		rssPct:      rssPct,
	}
}

// USER_HZ constant for Linux ticks. The agent already assumes the
// standard 100 elsewhere for CPU time conversion; pulled to the package
// scope so the start_time math reads the same number.
const userHZ = 100

// bootTimeCache holds /proc/stat's BootTime with a stochastic refresh
// schedule. BootTime can drift when NTP applies a wall-clock correction
// large enough to shift the kernel's computed btime, so we re-read
// periodically — but only with a 20% probability per 5-minute check
// once the cache is older than an hour. The randomness desynchronizes
// re-reads across agent instances so a deploy-time alignment doesn't
// produce a fleet-wide stampede.
//
// The first call always forces a refresh — the agent has no usable
// value to ship before it.
type bootTimeCache struct {
	mu          sync.Mutex
	value       uint64
	lastRefresh time.Time
	lastCheck   time.Time
	// rand is held per-cache (= per-agent-process) so two agents started
	// at the same wall-clock moment still pick different refresh
	// instants. Injected so tests can pin behavior.
	rand *rand.Rand
}

func newBootTimeCache() *bootTimeCache {
	// math/rand/v2 PCG seeded from current time — deterministic across
	// the agent process lifetime, distinct across agents. Non-crypto
	// rand is intentional — this is just refresh jitter, not a secret.
	seed1 := uint64(time.Now().UnixNano())
	return &bootTimeCache{rand: rand.New(rand.NewPCG(seed1, seed1>>1))} //#nosec G404 -- jitter, not crypto
}

// get returns the cached boot time, refreshing when the schedule says
// to. `now` is injected for testability; the call site passes
// `time.Now()`. `read` is the function that actually pulls a fresh
// boot time from /proc/stat — also injected so tests can supply a
// scripted source instead of touching the filesystem.
//
// Refresh policy:
//   - First call (lastRefresh zero): always refresh.
//   - Subsequent calls: check the throttle every 5min (lastCheck), then
//     refresh only if the cached value is older than 1h AND a 20%
//     dice roll wins.
//   - If `read` fails or returns 0, preserve the previously cached
//     value rather than corrupt it with a temporary procfs glitch.
func (c *bootTimeCache) get(now time.Time, read func() (uint64, error)) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.lastRefresh.IsZero() {
		if v, err := read(); err == nil && v > 0 {
			c.value = v
			c.lastRefresh = now
		}
		c.lastCheck = now
		return c.value
	}

	if now.Sub(c.lastCheck) >= 5*time.Minute {
		c.lastCheck = now
		if now.Sub(c.lastRefresh) >= time.Hour && c.rand.Float64() < 0.2 {
			if v, err := read(); err == nil && v > 0 {
				c.value = v
				c.lastRefresh = now
			}
		}
	}
	return c.value
}

// computeStartedAndUptime turns a process's clock-ticks-since-boot
// Starttime + the host's BootTime into a Unix-epoch start time (nanos)
// and a live uptime (seconds). Both are missing — (0, nil) — when
// bootTime is 0: the caller hasn't yet read /proc/stat successfully, and a
// start time anchored on 1970 would be a fake one.
//
// Clock-skew guard: if `now < startedAt` (only possible if the wall
// clock jumped backward after the process started), uptime stays at 0
// instead of underflowing the uint64.
func computeStartedAndUptime(starttime, bootTime uint64, now time.Time) (startedAtUnixNano int64, uptimeSeconds *uint64) {
	if bootTime == 0 {
		return 0, nil
	}
	startedAtUnix := bootTime + (starttime / userHZ)
	nowUnix := safeconv.U64(now.Unix())
	if nowUnix < startedAtUnix {
		return safeconv.I64(startedAtUnix) * int64(time.Second), new(uint64)
	}
	return safeconv.I64(startedAtUnix) * int64(time.Second), new(nowUnix - startedAtUnix)
}

// New creates a new process metrics collector. A nil scrub ships raw command lines.
func New(sink collector.Sink, hostID uuid.UUID, host, mode string, topN int, scrub *Scrubber) (*Collector, error) {
	fs, err := procfs.NewDefaultFS()
	if err != nil {
		return nil, fmt.Errorf("open procfs: %w", err)
	}
	return newWithFS(sink, hostID, host, mode, topN, scrub, fs), nil
}

// newWithFS builds a collector over an arbitrary procfs root so tests can point
// at a fixture /proc tree (procfs.NewFS) and assert parsed values.
func newWithFS(sink collector.Sink, hostID uuid.UUID, host, mode string, topN int, scrub *Scrubber, fs procfs.FS) *Collector {
	if mode == "" {
		mode = "top"
	}
	if topN <= 0 {
		topN = 25
	}

	return &Collector{
		sink:         sink,
		hostIDBin:    hostID[:],
		host:         host,
		fs:           fs,
		mode:         mode,
		topN:         topN,
		scrub:        scrub,
		prevProc:     make(map[procKey]procCPU),
		uidCache:     make(map[uint64]string),
		cmdlineCache: make(map[procKey]cachedCmdline),
		bootTime:     newBootTimeCache(),
	}
}

// lookupUsername resolves a UID to username via /etc/passwd (cached).
// Falls back to the numeric UID if lookup fails (e.g. UID belongs to a
// container with its own user database).
func (c *Collector) lookupUsername(uid uint64) string {
	c.uidMu.RLock()
	if name, ok := c.uidCache[uid]; ok {
		c.uidMu.RUnlock()
		return name
	}
	c.uidMu.RUnlock()

	// LookupId can be slow; do it without holding any lock.
	uidStr := strconv.FormatUint(uid, 10)
	var name string
	if u, err := user.LookupId(uidStr); err == nil {
		name = u.Username
	} else {
		name = uidStr
	}

	c.uidMu.Lock()
	c.uidCache[uid] = name
	c.uidMu.Unlock()
	return name
}

// Name returns the collector name.
func (c *Collector) Name() string {
	return "process"
}

// Collect gathers process metrics and sends them to the sink.
func (c *Collector) Collect(ctx context.Context) error {
	procs, err := c.fs.AllProcs()
	if err != nil {
		return fmt.Errorf("read processes: %w", err)
	}

	now := time.Now()
	memTotalBytes := c.memTotalBytes()
	// Resolved once per Collect; 0 until /proc/stat has been read successfully,
	// which buildMetric ships as no start time and no uptime.
	bootTime := c.bootTime.get(now, c.readBootTime)

	allProcs := c.snapshot(procs, now)
	c.pruneCaches(allProcs, now)

	selected := selectProcs(allProcs, c.mode, c.topN)
	metrics := make([]*ingestpb.ProcessMetric, 0, len(selected))
	for i := range selected {
		metrics = append(metrics, c.buildMetric(&selected[i], now, bootTime, memTotalBytes))
	}

	if len(metrics) > 0 {
		c.sink.Send(&collector.Message{Processes: metrics})
	}
	return nil
}

// memTotalBytes reads MemTotal once per collection, in bytes so the RSS
// percentage compares like with like (see memoryFields).
func (c *Collector) memTotalBytes() uint64 {
	meminfo, err := c.fs.Meminfo()
	if err != nil || meminfo.MemTotalBytes == nil {
		return 0
	}
	return *meminfo.MemTotalBytes
}

func (c *Collector) readBootTime() (uint64, error) {
	s, err := c.fs.Stat()
	if err != nil {
		return 0, err
	}
	return s.BootTime, nil
}

// snapshot reads stat/status/io for every live process. A process that
// exits mid-read is skipped; io needs root and is left out without it.
func (c *Collector) snapshot(procs procfs.Procs, now time.Time) []procData {
	all := make([]procData, 0, len(procs))
	for _, proc := range procs {
		stat, err := proc.Stat()
		if err != nil {
			continue
		}
		status, err := proc.NewStatus()
		if err != nil {
			continue
		}
		var io *procfs.ProcIO
		if read, err := proc.IO(); err == nil {
			io = &read
		}
		key := procKey{pid: proc.PID, starttime: stat.Starttime}
		userPct, systemPct := c.calculateCPUPct(key, uint64(stat.UTime), uint64(stat.STime), now)
		all = append(all, procData{
			proc:         proc,
			pid:          proc.PID,
			stat:         stat,
			status:       status,
			io:           io,
			cpuUserPct:   userPct,
			cpuSystemPct: systemPct,
			cpuPct:       userPct + systemPct,
		})
	}
	return all
}

// pruneCaches advances the CPU-delta clock and drops dead processes from the
// per-process caches so they do not grow with pid churn.
func (c *Collector) pruneCaches(all []procData, now time.Time) {
	live := make(map[procKey]bool, len(all))
	for i := range all {
		live[keyOf(&all[i])] = true
	}

	c.cpuMu.Lock()
	c.prevTime = now
	for key := range c.prevProc {
		if !live[key] {
			delete(c.prevProc, key)
		}
	}
	c.cpuMu.Unlock()

	c.cmdlineMu.Lock()
	for key := range c.cmdlineCache {
		if !live[key] {
			delete(c.cmdlineCache, key)
		}
	}
	c.cmdlineMu.Unlock()
}

// validUTF8 replaces the bytes a protobuf string cannot hold: names and
// arguments are any bytes, and one invalid string fails its whole batch.
func validUTF8(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }

// cmdline returns the process's scrubbed command line, cached while its name
// stays the same: it rarely changes for a long-running process, and the raw
// arguments never leave this function.
func (c *Collector) cmdline(p *procData) string {
	key := keyOf(p)
	c.cmdlineMu.RLock()
	cached, ok := c.cmdlineCache[key]
	c.cmdlineMu.RUnlock()
	if ok && cached.comm == p.stat.Comm {
		return cached.cmdline
	}
	// Reading /proc/<pid>/cmdline takes the target's mmap_lock. A process in
	// uninterruptible sleep may be holding it — a page fault on a stale NFS
	// mapping, a core dump in progress — and then this read blocks with it,
	// which is why `ps` hangs on such a host. The state comes from
	// /proc/<pid>/stat, which needs no such lock. Left uncached, so the next
	// scrape tries again once the process moves on.
	if p.stat.State == "D" {
		return ""
	}
	parts, _ := p.proc.CmdLine()
	if c.scrub != nil {
		parts = c.scrub.Scrub(parts)
	}
	cmdline := validUTF8(strings.Join(parts, " "))
	c.cmdlineMu.Lock()
	c.cmdlineCache[key] = cachedCmdline{comm: p.stat.Comm, cmdline: cmdline}
	c.cmdlineMu.Unlock()
	return cmdline
}

// buildMetric turns one snapshot into the wire metric.
func (c *Collector) buildMetric(p *procData, now time.Time, bootTime, memTotalBytes uint64) *ingestpb.ProcessMetric {
	// The raw cgroup path is not sent: only the short container id and the
	// runtime label read from it are.
	cgroup, _ := p.proc.Cgroups()
	runtime, containerID := runtimeAndContainer(cgroupsToStrings(cgroup))

	username := ""
	if len(p.status.UIDs) > 0 {
		username = c.lookupUsername(p.status.UIDs[0])
	}
	mem := computeMemoryFields(&p.status, memTotalBytes)
	startedAtNanos, uptimeSecs := computeStartedAndUptime(p.stat.Starttime, bootTime, now)

	m := &ingestpb.ProcessMetric{
		HostId:            c.hostIDBin,
		TimestampUnixNano: now.UnixNano(),
		Host:              c.host,

		// Identity
		Pid:     safeconv.U32(p.pid),
		Name:    validUTF8(p.stat.Comm),
		Cmdline: c.cmdline(p),
		User:    username,

		// Hierarchy
		ParentPid:  safeconv.U32(p.stat.PPID),
		NumThreads: safeconv.U32(p.stat.NumThreads),

		// CPU; the tick counters are in USER_HZ
		CpuUserPct:      p.cpuUserPct,
		CpuSystemPct:    p.cpuSystemPct,
		CpuTotalPct:     p.cpuPct,
		CpuTimeUserMs:   safeconv.U64((p.stat.UTime * 1000) / userHZ),
		CpuTimeSystemMs: safeconv.U64((p.stat.STime * 1000) / userHZ),

		// Memory (bytes; see memoryFields for the unit contract)
		MemRssBytes:    mem.rssBytes,
		MemVmsBytes:    mem.vmsBytes,
		MemSharedBytes: mem.sharedBytes,
		MemDataBytes:   mem.dataBytes,
		MemRssPct:      mem.rssPct,

		FdLimit: fdSoftLimit(p.proc),

		// State
		State: p.stat.State,
		Nice:  safeconv.I32(p.stat.Nice),

		// Timing
		StartTimeUnixNano: startedAtNanos,
		UptimeSeconds:     uptimeSecs,

		// Container
		Runtime:     runtime,
		ContainerId: containerID,

		// Faults (/proc/<pid>/stat) + context switches (/proc/<pid>/status).
		PageMinorFaults:             safeconv.U64(p.stat.MinFlt),
		PageMajorFaults:             safeconv.U64(p.stat.MajFlt),
		VoluntaryContextSwitches:    p.status.VoluntaryCtxtSwitches,
		NonvoluntaryContextSwitches: p.status.NonVoluntaryCtxtSwitches,
	}
	if p.io != nil {
		m.IoReadBytes, m.IoWriteBytes = &p.io.RChar, &p.io.WChar
		m.IoReadOps, m.IoWriteOps = &p.io.SyscR, &p.io.SyscW
	}
	if n, err := p.proc.FileDescriptorsLen(); err == nil {
		m.FdOpen = new(safeconv.U32(n))
	}
	return m
}

// fdSoftLimit returns the process's "Max open files" soft limit from
// /proc/<pid>/limits, clamped into the uint32 proto column. procfs maps the
// literal "unlimited" to MaxUint64: that, any other value too large for uint32
// and a read error (process exited, permission) all yield nil, no known limit.
func fdSoftLimit(proc procfs.Proc) *uint32 {
	limits, err := proc.Limits()
	if err != nil || limits.OpenFiles > math.MaxUint32 {
		return nil
	}
	return new(uint32(limits.OpenFiles))
}

// calculateCPUPct returns the process's user and system CPU percentages over
// the interval since the previous collection; the first sighting of a process
// yields 0. prevTime is updated once per collection cycle in Collect(), not here.
func (c *Collector) calculateCPUPct(key procKey, utime, stime uint64, now time.Time) (userPct, systemPct float32) {
	c.cpuMu.Lock()
	defer c.cpuMu.Unlock()

	prev, exists := c.prevProc[key]
	c.prevProc[key] = procCPU{utime: utime, stime: stime}
	if !exists || c.prevTime.IsZero() {
		return 0, 0
	}
	deltaTime := now.Sub(c.prevTime).Seconds()
	if deltaTime <= 0 {
		return 0, 0
	}

	// Tick counters are in USER_HZ: userHZ ticks per second is one full CPU.
	pct := func(cur, old uint64) float32 {
		if cur < old {
			return 0
		}
		return float32(float64(cur-old) / deltaTime / userHZ * 100)
	}
	return pct(utime, prev.utime), pct(stime, prev.stime)
}

// selectProcs returns the subset of processes to report.
//
// In "all" mode it returns the input as-is. In "top" mode it picks the union
// of the top-N by CPU% and top-N by RSS. We sort indices (ints) instead of
// the full procData structs to avoid copying ~hundreds of large structs per
// collect cycle.
func selectProcs(allProcs []procData, mode string, topN int) []procData {
	if mode == "all" {
		return allProcs
	}
	if topN <= 0 || len(allProcs) <= topN {
		return allProcs
	}

	idx := make([]int, len(allProcs))
	for i := range idx {
		idx[i] = i
	}

	// Top by CPU.
	sort.Slice(idx, func(i, j int) bool {
		return allProcs[idx[i]].cpuPct > allProcs[idx[j]].cpuPct
	})
	picked := make(map[int]bool, 2*topN)
	for i := 0; i < topN && i < len(idx); i++ {
		picked[idx[i]] = true
	}

	// Top by memory (RSS).
	sort.Slice(idx, func(i, j int) bool {
		return allProcs[idx[i]].status.VmRSS > allProcs[idx[j]].status.VmRSS
	})
	for i := 0; i < topN && i < len(idx); i++ {
		picked[idx[i]] = true
	}

	out := make([]procData, 0, len(picked))
	for i := range allProcs {
		if picked[i] {
			out = append(out, allProcs[i])
		}
	}
	return out
}

// cgroupsToStrings converts []procfs.Cgroup to []string (paths only).
func cgroupsToStrings(cgroups []procfs.Cgroup) []string {
	paths := make([]string, len(cgroups))
	for i, cg := range cgroups {
		paths[i] = cg.Path
	}
	return paths
}

// Runtime labels emitted in the Runtime field.
const (
	runtimeDocker     = "docker"
	runtimeContainerd = "containerd"
	runtimeCRIO       = "cri-o"
	runtimePodman     = "podman"
	runtimeSystemd    = "systemd"
	runtimeUnknown    = "unknown"
)

// containerCgroup matches a container's cgroup: docker/<id>, or <runtime>-<id>.scope
// under the systemd driver. The id is what tells it from a service named after a
// runtime (docker-cleanup.service) and from CRI-O's monitor (crio-conmon-<id>).
var containerCgroup = regexp.MustCompile(`/(docker|cri-containerd|crio|libpod)[-/]([0-9a-f]{12})[0-9a-f]*(?:\.scope)?(?:/|$)`)

var runtimeOfCgroup = map[string]string{
	"docker":         runtimeDocker,
	"cri-containerd": runtimeContainerd,
	"crio":           runtimeCRIO,
	"libpod":         runtimePodman,
}

// runtimeAndContainer reads from a process's cgroup paths the runtime managing
// it and its container's id, in the 12 characters `docker ps` shows. Outside a
// container the id is empty, and the runtime systemd or unknown.
func runtimeAndContainer(cgroups []string) (runtime, containerID string) {
	for _, cg := range cgroups {
		if m := containerCgroup.FindStringSubmatch(cg); m != nil {
			return runtimeOfCgroup[m[1]], m[2]
		}
	}
	for _, cg := range cgroups {
		if strings.Contains(cg, "/system.slice/") ||
			strings.Contains(cg, "/user.slice/") ||
			strings.Contains(cg, "/machine.slice/") ||
			strings.Contains(cg, "/init.scope") {
			return runtimeSystemd, ""
		}
	}
	return runtimeUnknown, ""
}
