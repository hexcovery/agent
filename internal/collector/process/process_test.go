package process

import (
	"bytes"
	"context"
	"errors"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/procfs"

	ingestpb "github.com/hexcovery/api/ingest/v1"

	"github.com/hexcovery/agent/internal/collector/collectortest"
	"github.com/hexcovery/agent/internal/safeconv"
)

// TestCollector_Fixtures parses a fixture /proc tree (one process, pid 1000)
// and asserts the exact emitted ProcessMetric cross-platform — covering the
// stat + status + io parsing the live-host smoke test can't pin down. Note
// memory comes from status (VmRSS in bytes), NOT from stat.rss pages.
func TestCollector_Fixtures(t *testing.T) {
	fs, err := procfs.NewFS("testdata/proc")
	if err != nil {
		t.Fatalf("open fixture procfs: %v", err)
	}
	sink := &collectortest.Sink{}
	col := newWithFS(sink, uuid.New(), "fixture-host", "all", 25, NewScrubber(nil), fs)

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	msgs := sink.Messages()
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	var p *ingestpb.ProcessMetric
	for _, m := range msgs[0].Processes {
		if m.Pid == 1000 {
			p = m
		}
	}
	if p == nil {
		t.Fatalf("pid 1000 not found in %d processes", len(msgs[0].Processes))
	}

	if p.Name != "myproc" {
		t.Errorf("Name = %q, want myproc", p.Name)
	}
	if p.ParentPid != 1 {
		t.Errorf("ParentPid = %d, want 1", p.ParentPid)
	}
	if p.NumThreads != 7 {
		t.Errorf("NumThreads = %d, want 7", p.NumThreads)
	}
	if p.State != "S" {
		t.Errorf("State = %q, want S", p.State)
	}
	// status VmRSS 48000 kB → bytes (procfs returns *1024).
	if p.MemRssBytes != 48000*1024 {
		t.Errorf("MemRssBytes = %d, want %d (VmRSS in bytes)", p.MemRssBytes, 48000*1024)
	}
	if p.MemVmsBytes != 1000000*1024 {
		t.Errorf("MemVmsBytes = %d, want %d", p.MemVmsBytes, 1000000*1024)
	}
	if p.GetIoReadBytes() != 111111 || p.GetIoWriteBytes() != 222222 {
		t.Errorf("IO bytes = r%d/w%d, want r111111/w222222", p.GetIoReadBytes(), p.GetIoWriteBytes())
	}

	assertProcExtras(t, p)
}

// assertProcExtras checks the faults, context switches, and FD limit parsed
// from the pid-1000 fixture. Split out of TestCollector_Fixtures to keep that
// function under the cyclomatic-complexity limit.
func assertProcExtras(t *testing.T, p *ingestpb.ProcessMetric) {
	t.Helper()

	// The fixture cmdline carries --password=hunter2: the value must not
	// reach the wire.
	if p.Cmdline != "myproc --password=******** --port=8080" {
		t.Errorf("Cmdline = %q, want the password scrubbed", p.Cmdline)
	}
	if p.MemSharedBytes != 1024*1024 {
		t.Errorf("MemSharedBytes = %d, want %d (RssShmem in bytes)", p.MemSharedBytes, 1024*1024)
	}

	// Faults from /proc/1000/stat (minflt=200, majflt=3).
	if p.PageMinorFaults != 200 {
		t.Errorf("PageMinorFaults = %d, want 200", p.PageMinorFaults)
	}
	if p.PageMajorFaults != 3 {
		t.Errorf("PageMajorFaults = %d, want 3", p.PageMajorFaults)
	}

	// Context switches from /proc/1000/status.
	if p.VoluntaryContextSwitches != 1500 {
		t.Errorf("VoluntaryContextSwitches = %d, want 1500", p.VoluntaryContextSwitches)
	}
	if p.NonvoluntaryContextSwitches != 42 {
		t.Errorf("NonvoluntaryContextSwitches = %d, want 42", p.NonvoluntaryContextSwitches)
	}

	// FD soft limit from /proc/1000/limits ("Max open files" soft = 1024).
	if p.GetFdLimit() != 1024 {
		t.Errorf("FdLimit = %d, want 1024", p.GetFdLimit())
	}
}

// TestFdSoftLimit_Unlimited asserts the "unlimited" soft limit (procfs maps it
// to MaxUint64) is not reported: there is no number to give.
func TestFdSoftLimit_Unlimited(t *testing.T) {
	fs, err := procfs.NewFS("testdata/proc_unlimited")
	if err != nil {
		t.Fatalf("open fixture procfs: %v", err)
	}
	proc, err := fs.Proc(1000)
	if err != nil {
		t.Fatalf("open proc 1000: %v", err)
	}
	if got := fdSoftLimit(proc); got != nil {
		t.Errorf("fdSoftLimit(unlimited) = %d, want none", *got)
	}
}

// A process whose /proc/<pid>/io and fd directory cannot be read reports neither
// its I/O nor its open files.
func TestCollector_UnreadableIsAbsent(t *testing.T) {
	root := fixtureCopy(t)
	for _, name := range []string{"io", "fd", "limits"} {
		if err := os.RemoveAll(filepath.Join(root, "1000", name)); err != nil {
			t.Fatal(err)
		}
	}
	fs, err := procfs.NewFS(root)
	if err != nil {
		t.Fatal(err)
	}
	sink := &collectortest.Sink{}
	if err := newWithFS(sink, uuid.New(), "h", "all", 25, nil, fs).Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, p := range sink.Messages()[0].Processes {
		if p.Pid != 1000 {
			continue
		}
		if p.IoReadBytes != nil || p.IoWriteBytes != nil || p.IoReadOps != nil || p.IoWriteOps != nil || p.FdOpen != nil || p.FdLimit != nil {
			t.Errorf("reported what it could not read: %+v", p)
		}
		return
	}
	t.Fatal("pid 1000 not reported")
}

func TestCollector(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Skipping test on non-Linux OS")
	}

	sink := &collectortest.Sink{}
	hostID := uuid.New()

	col, err := New(sink, hostID, "test-host", "top", 10, NewScrubber(nil))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	msgs := sink.Messages()
	if len(msgs) != 1 {
		t.Fatalf("len(messages) = %d, want 1", len(msgs))
	}

	msg := msgs[0]
	if len(msg.Processes) == 0 {
		t.Fatalf("len(Processes) = 0, want > 0")
	}

	// Verify process metric fields
	proc := msg.Processes[0]
	if proc.Host != "test-host" {
		t.Errorf("Host = %s, want test-host", proc.Host)
	}
	if proc.Pid == 0 {
		t.Errorf("PID is zero")
	}
	if proc.Name == "" {
		t.Errorf("Name is empty")
	}
	if proc.TimestampUnixNano == 0 {
		t.Errorf("TimestampUnixNano is zero")
	}
}

func TestCollectorAllMode(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Skipping test on non-Linux OS")
	}

	sink := &collectortest.Sink{}
	hostID := uuid.New()

	col, err := New(sink, hostID, "test-host", "all", 0, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	msgs := sink.Messages()
	if len(msgs) != 1 {
		t.Fatalf("len(messages) = %d, want 1", len(msgs))
	}

	own := safeconv.U32(os.Getpid())
	if !slices.ContainsFunc(msgs[0].Processes, func(p *ingestpb.ProcessMetric) bool { return p.Pid == own }) {
		t.Errorf("this process (%d) is not among the %d reported in 'all' mode", own, len(msgs[0].Processes))
	}
}

// User and system time are reported separately, each as a share of one CPU
// over the interval since the previous collection.
func TestCalculateCPUPctSplitsUserAndSystem(t *testing.T) {
	fs, err := procfs.NewFS("testdata/proc")
	if err != nil {
		t.Fatalf("open fixture procfs: %v", err)
	}
	col := newWithFS(&collectortest.Sink{}, uuid.New(), "h", "all", 25, nil, fs)
	start := time.Now()

	key := procKey{pid: 1, starttime: 7}
	if u, s := col.calculateCPUPct(key, 100, 50, start); u != 0 || s != 0 {
		t.Fatalf("first sighting = %v/%v, want 0/0", u, s)
	}
	col.prevTime = start

	// 10 user ticks + 5 system ticks over one second at USER_HZ=100.
	u, s := col.calculateCPUPct(key, 110, 55, start.Add(time.Second))
	if u < 9.99 || u > 10.01 || s < 4.99 || s > 5.01 {
		t.Errorf("cpu pct = user %v / system %v, want 10 / 5", u, s)
	}

	// The PID handed to another process: its ticks are not the old one's.
	reused := procKey{pid: 1, starttime: 900}
	if u, s := col.calculateCPUPct(reused, 5000, 5000, start.Add(time.Second)); u != 0 || s != 0 {
		t.Errorf("first sighting of a reused PID = %v/%v, want 0/0", u, s)
	}
}

func TestSelectProcs(t *testing.T) {
	mk := func(pid int, cpu float32, rss uint64) procData {
		p := procData{pid: pid, cpuPct: cpu}
		p.status.VmRSS = rss
		return p
	}

	all := []procData{
		mk(1, 90, 100), // top CPU, low mem
		mk(2, 5, 1000), // top mem, low CPU
		mk(3, 50, 500),
		mk(4, 0, 0),    // bottom on both
		mk(5, 30, 750), // top mem too
	}

	t.Run("all mode returns input", func(t *testing.T) {
		got := selectProcs(all, "all", 2)
		if len(got) != len(all) {
			t.Errorf("len = %d, want %d", len(got), len(all))
		}
	})

	t.Run("top mode picks union of cpu+mem", func(t *testing.T) {
		got := selectProcs(all, "top", 2)
		// Top 2 by CPU = pid 1 (90) and pid 3 (50).
		// Top 2 by RSS = pid 2 (1000) and pid 5 (750).
		// Union = {1, 2, 3, 5}; pid 4 should not appear.
		seen := make(map[int]bool)
		for _, p := range got {
			seen[p.pid] = true
		}
		for _, want := range []int{1, 2, 3, 5} {
			if !seen[want] {
				t.Errorf("expected pid %d in result, got %v", want, seen)
			}
		}
		if seen[4] {
			t.Errorf("pid 4 should not be selected (lowest on both)")
		}
	})

	t.Run("top mode with topN larger than population returns all", func(t *testing.T) {
		got := selectProcs(all, "top", 99)
		if len(got) != len(all) {
			t.Errorf("len = %d, want %d", len(got), len(all))
		}
	})

	t.Run("top mode with topN=0 returns all", func(t *testing.T) {
		got := selectProcs(all, "top", 0)
		if len(got) != len(all) {
			t.Errorf("len = %d, want %d", len(got), len(all))
		}
	})
}

func TestRuntimeAndContainer(t *testing.T) {
	const (
		id    = "abc123456789def0abc123456789def0abc123456789def0abc123456789def0"
		short = "abc123456789"
	)
	tests := []struct {
		name        string
		cgroups     []string
		runtime, id string
	}{
		{"docker, cgroupfs driver", []string{"/docker/" + id}, runtimeDocker, short},
		{"docker, a cgroup inside the container", []string{"/docker/" + id + "/system.slice"}, runtimeDocker, short},
		{"docker, systemd driver", []string{"/system.slice/docker-" + id + ".scope"}, runtimeDocker, short},
		{"kubernetes containerd", []string{"/kubepods.slice/kubepods-pod1.slice/cri-containerd-" + id + ".scope"}, runtimeContainerd, short},
		{"kubernetes cri-o", []string{"/kubepods.slice/kubepods-pod1.slice/crio-" + id + ".scope"}, runtimeCRIO, short},
		{"podman", []string{"/machine.slice/libpod-" + id + ".scope"}, runtimePodman, short},
		{
			// The container pattern wins over the systemd fallback that also matches.
			"kubernetes containerd, several hierarchies",
			[]string{"/system.slice/containerd.service", "/kubepods.slice/kubepods-pod1.slice/cri-containerd-" + id + ".scope"},
			runtimeContainerd, short,
		},
		{"a service named after docker", []string{"/system.slice/docker-cleanup.service"}, runtimeSystemd, ""},
		{"the cri-o monitor of a container", []string{"/system.slice/crio-conmon-" + id + ".scope"}, runtimeSystemd, ""},
		{"systemd service", []string{"/system.slice/sshd.service"}, runtimeSystemd, ""},
		{"systemd user slice", []string{"/user.slice/user-1000.slice/session.scope"}, runtimeSystemd, ""},
		{"systemd init scope", []string{"/init.scope"}, runtimeSystemd, ""},
		{"cgroup root", []string{"/"}, runtimeUnknown, ""},
		{"empty", nil, runtimeUnknown, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runtime, id := runtimeAndContainer(tt.cgroups)
			if runtime != tt.runtime || id != tt.id {
				t.Errorf("runtimeAndContainer(%q) = %q, %q; want %q, %q", tt.cgroups, runtime, id, tt.runtime, tt.id)
			}
		})
	}
}

// fixtureCopy is testdata/proc in a directory the test may change.
func fixtureCopy(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	if err := os.CopyFS(root, os.DirFS("testdata/proc")); err != nil {
		t.Fatal(err)
	}
	return root
}

func writeCmdline(t *testing.T, root, cmdline string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, "1000", "cmdline"), []byte(cmdline), 0o600); err != nil {
		t.Fatal(err)
	}
}

func renameProcess(t *testing.T, root, name string) {
	t.Helper()
	path := filepath.Join(root, "1000", "stat")
	stat, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, bytes.Replace(stat, []byte("(myproc)"), []byte("("+name+")"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
}

func fixtureProcess(t *testing.T, sink *collectortest.Sink) *ingestpb.ProcessMetric {
	t.Helper()
	msgs := sink.Messages()
	for _, p := range msgs[len(msgs)-1].Processes {
		if p.Pid == 1000 {
			return p
		}
	}
	t.Fatal("pid 1000 not reported")
	return nil
}

// Both are any bytes on Linux, and one invalid string would fail the export of
// every process in the batch.
func TestNameAndCmdlineAreValidUTF8(t *testing.T) {
	root := fixtureCopy(t)
	renameProcess(t, root, "caf\xe9")
	writeCmdline(t, root, "caf\xe9\x00/tmp/\xff\x00")
	fs, err := procfs.NewFS(root)
	if err != nil {
		t.Fatal(err)
	}
	sink := &collectortest.Sink{}
	if err := newWithFS(sink, uuid.New(), "h", "all", 25, nil, fs).Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	p := fixtureProcess(t, sink)
	if p.Name != "caf\uFFFD" || p.Cmdline != "caf\uFFFD /tmp/\uFFFD" {
		t.Errorf("name %q, cmdline %q: want the invalid bytes replaced", p.Name, p.Cmdline)
	}
}

// execve keeps the PID and the start time: a process first seen between fork
// and exec has its parent's command line until then.
func TestCmdlineIsReadAgainAfterExec(t *testing.T) {
	root := fixtureCopy(t)
	fs, err := procfs.NewFS(root)
	if err != nil {
		t.Fatal(err)
	}
	sink := &collectortest.Sink{}
	col := newWithFS(sink, uuid.New(), "h", "all", 25, nil, fs)
	if err := col.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	renameProcess(t, root, "worker")
	writeCmdline(t, root, "worker\x00--queue=mail\x00")
	if err := col.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := fixtureProcess(t, sink).Cmdline; got != "worker --queue=mail" {
		t.Errorf("cmdline = %q, want the one after the exec", got)
	}
}

// TestComputeMemoryFields pins the unit contract: prometheus/procfs returns
// VmRSS/VmSize/VmData already in bytes, and the percentage must compare bytes
// to bytes (MemTotalBytes, not MemTotal, which is in kB).
func TestComputeMemoryFields(t *testing.T) {
	// stress-ng-cpu-like values: ~44 MB resident on a 2 GB host. The
	// procfs library would already have multiplied the /proc/[pid]/status
	// KB values by 1024 before populating these fields.
	status := &procfs.ProcStatus{
		VmRSS:  46_000_000,    // ~44 MB
		VmSize: 1_400_000_000, // ~1.3 GB (big address space, normal for stress-ng)
		VmData: 88_000_000,    // ~84 MB
	}
	const memTotalBytes = uint64(2_000_000_000) // ~1.86 GB host

	got := computeMemoryFields(status, memTotalBytes)

	// Bytes pass through unchanged: a stray * 1024 would give 47_104_000_000.
	if got.rssBytes != 46_000_000 {
		t.Errorf("rssBytes = %d, want 46_000_000 (no double conversion)", got.rssBytes)
	}
	if got.vmsBytes != 1_400_000_000 {
		t.Errorf("vmsBytes = %d, want 1_400_000_000", got.vmsBytes)
	}
	if got.dataBytes != 88_000_000 {
		t.Errorf("dataBytes = %d, want 88_000_000", got.dataBytes)
	}

	// 46e6 / 2e9 * 100 = 2.3%; against MemTotal in kB it would be ~2300%.
	want := float32(2.3)
	if got.rssPct < want-0.1 || got.rssPct > want+0.1 {
		t.Errorf("rssPct = %f, want ~%f", got.rssPct, want)
	}
}

// TestComputeMemoryFields_GuardsAgainstZeroes verifies the helper doesn't
// divide by zero when meminfo failed and produces a sane percentage when
// VmRSS itself is zero (kernel threads).
func TestComputeMemoryFields_GuardsAgainstZeroes(t *testing.T) {
	t.Run("zero memTotal", func(t *testing.T) {
		got := computeMemoryFields(&procfs.ProcStatus{VmRSS: 100}, 0)
		if got.rssPct != 0 {
			t.Errorf("rssPct = %f, want 0 when memTotalBytes is 0", got.rssPct)
		}
	})
	t.Run("zero VmRSS", func(t *testing.T) {
		got := computeMemoryFields(&procfs.ProcStatus{}, 2_000_000_000)
		if got.rssPct != 0 {
			t.Errorf("rssPct = %f, want 0 when VmRSS is 0", got.rssPct)
		}
	})
}

// TestComputeStartedAndUptime pins the unit chain (ticks→seconds via
// userHZ, seconds→nanos) and the subtraction direction.
func TestComputeStartedAndUptime(t *testing.T) {
	t.Run("happy path: 600s after boot, 400s ago", func(t *testing.T) {
		// 60000 ticks at userHZ=100 = 600s since host boot.
		const starttime = uint64(60_000)
		const bootTime = uint64(1_700_000_000) // arbitrary recent epoch
		now := time.Unix(int64(bootTime+1000), 0)

		gotStarted, gotUptime := computeStartedAndUptime(starttime, bootTime, now)
		wantStarted := int64(bootTime+600) * int64(time.Second)
		if gotStarted != wantStarted {
			t.Errorf("startedAtUnixNano = %d, want %d", gotStarted, wantStarted)
		}
		if gotUptime == nil || *gotUptime != 400 {
			t.Errorf("uptimeSeconds = %v, want 400", gotUptime)
		}
	})

	t.Run("just-started process: uptime is 0 but startedAt is non-zero", func(t *testing.T) {
		// The discriminator the dashboard relies on: "Unknown" is keyed
		// off start_time being zero, NOT uptime. A real just-started
		// process must produce a non-zero start_time.
		const starttime = uint64(0)
		const bootTime = uint64(1_700_000_000)
		now := time.Unix(int64(bootTime), 0)

		gotStarted, gotUptime := computeStartedAndUptime(starttime, bootTime, now)
		if gotStarted == 0 {
			t.Errorf("startedAtUnixNano = 0, want > 0 for a real process")
		}
		if gotUptime == nil || *gotUptime != 0 {
			t.Errorf("uptimeSeconds = %v, want 0", gotUptime)
		}
	})
}

func TestComputeStartedAndUptime_HandlesMissingBootTime(t *testing.T) {
	// When /proc/stat couldn't be read (or the cache hasn't filled
	// yet), bootTime is 0. We must NOT compute a fake start_time
	// anchored on epoch: neither value is reported.
	gotStarted, gotUptime := computeStartedAndUptime(60_000, 0, time.Now())
	if gotStarted != 0 || gotUptime != nil {
		t.Errorf("got (%d, %v), want neither when bootTime is missing", gotStarted, gotUptime)
	}
}

func TestComputeStartedAndUptime_ClockSkew(t *testing.T) {
	// Wall clock jumped backward after the process started.
	// uptime must clamp to 0, not underflow uint64.
	const starttime = uint64(60_000) // 600s
	const bootTime = uint64(1_700_000_000)
	earlierNow := time.Unix(int64(bootTime+100), 0) // earlier than start_time

	_, gotUptime := computeStartedAndUptime(starttime, bootTime, earlierNow)
	if gotUptime == nil || *gotUptime != 0 {
		t.Errorf("uptimeSeconds = %v, want 0 under clock skew (no underflow)", gotUptime)
	}
}

// TestBootTimeCache covers the stochastic refresh schedule: first call
// always reads, subsequent calls only re-read once an hour has elapsed
// AND a 20% dice roll wins, throttled to one check per 5min.
func TestBootTimeCache(t *testing.T) {
	// Fixed seed so the dice rolls are deterministic per test.
	mkCache := func() *bootTimeCache {
		return &bootTimeCache{rand: rand.New(rand.NewPCG(1, 2))}
	}

	t.Run("first call always reads", func(t *testing.T) {
		c := mkCache()
		reads := 0
		read := func() (uint64, error) {
			reads++
			return 1_700_000_000, nil
		}
		now := time.Unix(2_000_000_000, 0)
		got := c.get(now, read)
		if got != 1_700_000_000 {
			t.Errorf("value = %d, want 1_700_000_000", got)
		}
		if reads != 1 {
			t.Errorf("read calls = %d, want 1 on first invocation", reads)
		}
	})

	t.Run("does not re-read inside the 5min check window", func(t *testing.T) {
		c := mkCache()
		reads := 0
		read := func() (uint64, error) {
			reads++
			return 1_700_000_000, nil
		}
		t0 := time.Unix(2_000_000_000, 0)
		c.get(t0, read)                                   // first call: reads
		c.get(t0.Add(30*time.Second), read)               // <5min: must NOT read
		c.get(t0.Add(4*time.Minute+59*time.Second), read) // still <5min: must NOT read
		if reads != 1 {
			t.Errorf("read calls = %d, want 1 within the 5min throttle window", reads)
		}
	})

	t.Run("does not re-read while cache is younger than 1h, even past 5min", func(t *testing.T) {
		c := mkCache()
		reads := 0
		read := func() (uint64, error) {
			reads++
			return 1_700_000_000, nil
		}
		t0 := time.Unix(2_000_000_000, 0)
		c.get(t0, read) // first call
		// 30 minutes later, well past the 5min check throttle but inside
		// the 1h freshness window — the dice doesn't even get rolled.
		c.get(t0.Add(30*time.Minute), read)
		if reads != 1 {
			t.Errorf("read calls = %d, want 1 inside 1h freshness window", reads)
		}
	})

	t.Run("preserves last good value when refresh read fails", func(t *testing.T) {
		// First call succeeds, then later refreshes start failing — the
		// cache must not zero out the value (the dashboard would then
		// show "Unknown" for a healthy host whose /proc/stat had a
		// transient hiccup).
		c := mkCache()
		first := true
		read := func() (uint64, error) {
			if first {
				first = false
				return 1_700_000_000, nil
			}
			return 0, errors.New("transient")
		}
		t0 := time.Unix(2_000_000_000, 0)
		c.get(t0, read)
		// Force a deterministic refresh window. Loop until a re-read
		// happens, capped so the test can't hang on a hostile rand
		// stream.
		var got uint64
		for i := 0; i < 200; i++ {
			got = c.get(t0.Add(time.Duration(i+1)*5*time.Minute+time.Hour), read)
		}
		if got != 1_700_000_000 {
			t.Errorf("value = %d, want 1_700_000_000 preserved through failed re-reads", got)
		}
	})
}

func TestCollectorName(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Skipping test on non-Linux OS")
	}

	sink := &collectortest.Sink{}
	col, err := New(sink, uuid.New(), "test-host", "top", 25, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if col.Name() != "process" {
		t.Errorf("Name() = %s, want process", col.Name())
	}
}
