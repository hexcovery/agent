package filesystem

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	"github.com/prometheus/procfs"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/safeconv"
)

// statfsResult is an OS-neutral view of statfs(2). syscall.Statfs_t has
// different field types per platform (and Fsid is extracted per-OS in
// getFsidPair), so the collector works against this struct — letting tests
// inject canned values without building a platform-specific syscall struct.
type statfsResult struct {
	blocks, bsize, bfree, bavail, files, ffree uint64
	fsidA, fsidB                               int32
}

// Collector collects filesystem metrics.
type Collector struct {
	sink      collector.Sink
	hostIDBin []byte
	host      string

	// Injectable seams (real impls in New; fakes in tests).
	mountsFn func() ([]*procfs.MountInfo, error)
	statfsFn func(path string) (statfsResult, error)

	// statTimeout overrides mountStatTimeout in tests; zero means the default.
	statTimeout time.Duration

	// stuck holds the mounts whose statfs has not come back. Written only by
	// the goroutine watching that mount.
	stuckMu sync.Mutex
	stuck   map[string]bool
}

// New creates a new filesystem metrics collector reading the live mounts + statfs.
func New(sink collector.Sink, hostID uuid.UUID, host string) *Collector {
	return &Collector{
		sink:      sink,
		hostIDBin: hostID[:],
		host:      host,
		mountsFn:  procfs.GetMounts,
		statfsFn:  realStatfs,
		stuck:     make(map[string]bool),
	}
}

// realStatfs runs statfs(2) and folds it (with the per-OS Fsid extraction)
// into the OS-neutral statfsResult.
func realStatfs(path string) (statfsResult, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return statfsResult{}, err
	}
	a, b := getFsidPair(&stat)
	// Bsize is the only field whose type differs by OS (int64 on Linux,
	// uint32 on darwin); the block/inode counts are uint64 on both.
	return statfsResult{
		blocks: stat.Blocks,
		bsize:  safeconv.U64(stat.Bsize),
		bfree:  stat.Bfree,
		bavail: stat.Bavail,
		files:  stat.Files,
		ffree:  stat.Ffree,
		fsidA:  a,
		fsidB:  b,
	}, nil
}

// Name returns the collector name.
func (c *Collector) Name() string {
	return "filesystem"
}

// mountStatTimeout bounds the wait for one statfs(2). A healthy filesystem
// answers in microseconds and a network one in milliseconds; this is the value
// node_exporter settled on for the same problem.
const mountStatTimeout = 5 * time.Second

// mountStat is one mount's answer, or its silence.
type mountStat struct {
	path string
	stat statfsResult
	ok   bool
}

// statMounts stats every eligible mount, off this goroutine and all at once.
//
// statfs(2) on a mount whose server has gone away does not fail and does not
// return: on a hard NFS or CIFS mount the thread sleeps uninterruptibly inside
// the kernel, where a context cannot reach it and no signal Go sends is fatal
// enough to break it out. Called inline it would wedge the collector for the
// life of the process, and one mount at a time would make the first scrape
// after a server dies cost one timeout per mount.
//
// A mount that does not answer is remembered and skipped until it does, so the
// cost is paid once rather than every 10 seconds. What stays behind is one
// thread parked in the syscall per stuck mount — nothing in Go can take that
// back — plus the goroutine waiting on it, which is cheap and is what clears
// the mount when the call finally returns.
func (c *Collector) statMounts(mounts []*procfs.MountInfo) map[string]statfsResult {
	out := make(chan mountStat, len(mounts))
	pending := 0
	for _, mount := range mounts {
		if !isRealFilesystem(mount.FSType) || c.isStuck(mount.MountPoint) {
			continue
		}
		pending++
		go c.statMount(mount.MountPoint, out)
	}

	stats := make(map[string]statfsResult, pending)
	for i := 0; i < pending; i++ {
		r := <-out
		if r.ok {
			stats[r.path] = r.stat
		}
	}
	return stats
}

// statMount answers for one mount within mountStatTimeout. The same goroutine
// owns both writes to the stuck set — marking on timeout and clearing when the
// syscall returns — so the two cannot cross and leave a mount marked forever.
func (c *Collector) statMount(path string, out chan<- mountStat) {
	done := make(chan mountStat, 1)
	go func() {
		stat, err := c.statfsFn(path)
		done <- mountStat{path: path, stat: stat, ok: err == nil}
	}()

	timeout := c.statTimeout
	if timeout == 0 {
		timeout = mountStatTimeout
	}

	select {
	case r := <-done:
		out <- r
	case <-time.After(timeout):
		c.setStuck(path, true)
		slog.Warn("filesystem did not answer, skipping it until it does",
			"mount", path, "after", timeout)
		out <- mountStat{path: path}

		<-done // the syscall returned at last: this mount is usable again
		c.setStuck(path, false)
		slog.Info("filesystem answered again, resuming collection", "mount", path)
	}
}

func (c *Collector) isStuck(path string) bool {
	c.stuckMu.Lock()
	defer c.stuckMu.Unlock()
	return c.stuck[path]
}

func (c *Collector) setStuck(path string, stuck bool) {
	c.stuckMu.Lock()
	defer c.stuckMu.Unlock()
	if stuck {
		if c.stuck == nil {
			c.stuck = make(map[string]bool)
		}
		c.stuck[path] = true
		return
	}
	delete(c.stuck, path)
}

// fsKey identifies a filesystem, so its bind mounts are reported once: by the
// kernel's id, or by device where the filesystem does not set one (NFS).
type fsKey struct {
	a, b   int32
	device string
}

func keyOf(mount *procfs.MountInfo, stat statfsResult) fsKey {
	if stat.fsidA == 0 && stat.fsidB == 0 {
		return fsKey{device: mount.Source}
	}
	return fsKey{a: stat.fsidA, b: stat.fsidB}
}

// mountUnescaper undoes the kernel's escapes in /proc/self/mountinfo, which
// procfs hands over as they are.
var mountUnescaper = strings.NewReplacer(`\040`, " ", `\011`, "\t", `\012`, "\n", `\043`, "#", `\134`, `\`)

// Collect gathers filesystem metrics and sends them to the sink.
func (c *Collector) Collect(ctx context.Context) error {
	mounts, err := c.mountsFn()
	if err != nil {
		return fmt.Errorf("read mounts: %w", err)
	}
	for _, m := range mounts {
		m.MountPoint, m.Source = mountUnescaper.Replace(m.MountPoint), mountUnescaper.Replace(m.Source)
	}

	now := time.Now()
	hostID := c.hostIDBin

	metrics := make([]*ingestpb.FilesystemMetric, 0, len(mounts))
	seen := make(map[fsKey]struct{}, len(mounts))

	stats := c.statMounts(mounts)

	for _, mount := range mounts {
		// Filter: only include real filesystems
		if !isRealFilesystem(mount.FSType) {
			continue
		}

		stat, ok := stats[mount.MountPoint]
		if !ok {
			// Unreadable, or the mount did not answer in time and is now
			// being skipped until it does.
			continue
		}

		key := keyOf(mount, stat)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}

		totalBytes := stat.blocks * stat.bsize
		freeBytes := stat.bfree * stat.bsize
		availBytes := stat.bavail * stat.bsize

		var usedBytes uint64
		if totalBytes >= freeBytes {
			usedBytes = totalBytes - freeBytes
		}

		var usedPct float32
		if totalBytes > 0 {
			usedPct = float32(usedBytes) / float32(totalBytes) * 100
		}

		var inodesUsed uint64
		if stat.files >= stat.ffree {
			inodesUsed = stat.files - stat.ffree
		}
		var inodesUsedPct *float32
		if stat.files > 0 {
			inodesUsedPct = new(float32(inodesUsed) / float32(stat.files) * 100)
		}

		metrics = append(metrics, &ingestpb.FilesystemMetric{
			HostId:            hostID,
			TimestampUnixNano: now.UnixNano(),
			Host:              c.host,
			Mountpoint:        strings.ToValidUTF8(mount.MountPoint, "\uFFFD"),
			Device:            strings.ToValidUTF8(mount.Source, "\uFFFD"),
			FsType:            mount.FSType,

			// Space
			CapacityBytes:  totalBytes,
			UsedBytes:      usedBytes,
			FreeBytes:      freeBytes,
			AvailableBytes: availBytes,
			UsedPct:        usedPct,

			// Inodes
			InodesTotal:   stat.files,
			InodesUsed:    inodesUsed,
			InodesFree:    stat.ffree,
			InodesUsedPct: inodesUsedPct,
		})
	}

	if len(metrics) > 0 {
		c.sink.Send(&collector.Message{
			Filesystems: metrics,
		})
	}

	return nil
}

// isRealFilesystem returns true for real filesystems (not virtual/pseudo filesystems).
func isRealFilesystem(fsType string) bool {
	realTypes := map[string]bool{
		"ext2":     true,
		"ext3":     true,
		"ext4":     true,
		"xfs":      true,
		"btrfs":    true,
		"zfs":      true,
		"f2fs":     true,
		"jfs":      true,
		"reiserfs": true,
		"ntfs":     true,
		"vfat":     true,
		"exfat":    true,
		"hfs":      true,
		"hfsplus":  true,
		"apfs":     true,
	}

	// Also include network filesystems
	if strings.HasPrefix(fsType, "nfs") || strings.HasPrefix(fsType, "cifs") {
		return true
	}

	return realTypes[fsType]
}
