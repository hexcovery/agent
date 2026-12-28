package filesystem

import (
	"context"
	"os"
	"reflect"
	"runtime"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/procfs"

	"github.com/hexcovery/agent/internal/collector/collectortest"
)

// TestCollector_Injected drives the collector with fake mounts + statfs (no
// live syscalls), asserting cross-platform: pseudo filesystems are filtered,
// bind mounts sharing an Fsid are deduped, and bytes/inodes are computed from
// blocks×bsize.
func TestCollector_Injected(t *testing.T) {
	mounts := []*procfs.MountInfo{
		{MountPoint: "/", Source: "/dev/sda1", FSType: "ext4"},
		{MountPoint: "/bind", Source: "/dev/sda1", FSType: "ext4"},  // bind mount, same Fsid → deduped
		{MountPoint: "/proc", Source: "proc", FSType: "proc"},       // pseudo → filtered
		{MountPoint: "/pool", Source: "/dev/sdb1", FSType: "btrfs"}, // no fixed number of inodes
	}
	statByPath := map[string]statfsResult{
		"/":     {blocks: 1000, bsize: 4096, bfree: 250, bavail: 200, files: 500, ffree: 100, fsidA: 1, fsidB: 2},
		"/bind": {blocks: 1000, bsize: 4096, bfree: 250, bavail: 200, files: 500, ffree: 100, fsidA: 1, fsidB: 2},
		"/pool": {blocks: 1000, bsize: 4096, bfree: 250, bavail: 200, fsidA: 3, fsidB: 4},
	}

	sink := &collectortest.Sink{}
	col := &Collector{
		sink: sink, host: "fixture-host",
		mountsFn: func() ([]*procfs.MountInfo, error) { return mounts, nil },
		statfsFn: func(p string) (statfsResult, error) { return statByPath[p], nil },
	}

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	msgs := sink.Messages()
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	fsm := msgs[0].Filesystems
	if len(fsm) != 2 {
		t.Fatalf("expected 2 filesystems (proc filtered, /bind deduped), got %d", len(fsm))
	}
	f := fsm[0]
	if f.Mountpoint != "/" || f.FsType != "ext4" {
		t.Errorf("got %s (%s), want / (ext4)", f.Mountpoint, f.FsType)
	}
	if f.CapacityBytes != 1000*4096 {
		t.Errorf("CapacityBytes = %d, want %d", f.CapacityBytes, 1000*4096)
	}
	if f.UsedBytes != (1000-250)*4096 {
		t.Errorf("UsedBytes = %d, want %d", f.UsedBytes, (1000-250)*4096)
	}
	if f.AvailableBytes != 200*4096 {
		t.Errorf("AvailableBytes = %d, want %d", f.AvailableBytes, 200*4096)
	}
	if f.InodesTotal != 500 || f.InodesUsed != 400 || f.InodesFree != 100 {
		t.Errorf("inodes = total%d/used%d/free%d, want 500/400/100", f.InodesTotal, f.InodesUsed, f.InodesFree)
	}
	if f.InodesUsedPct == nil || *f.InodesUsedPct != 80 {
		t.Errorf("InodesUsedPct = %v, want 80", f.InodesUsedPct)
	}
	if pool := fsm[1]; pool.InodesUsedPct != nil {
		t.Errorf("InodesUsedPct of a filesystem without inodes = %v, want absent", *pool.InodesUsedPct)
	}
}

// The kernel's NFS client leaves f_fsid at zero: every NFS mount answers with the
// same id, and only the export tells them apart.
func TestCollector_FilesystemsWithoutAnIDAreToldApartByDevice(t *testing.T) {
	mounts := []*procfs.MountInfo{
		{MountPoint: "/mnt/a", Source: "server:/a", FSType: "nfs4"},
		{MountPoint: "/mnt/b", Source: "server:/b", FSType: "nfs4"},
		{MountPoint: "/mnt/a-again", Source: "server:/a", FSType: "nfs4"},
	}
	sink := &collectortest.Sink{}
	col := &Collector{
		sink: sink, host: "fixture-host",
		mountsFn: func() ([]*procfs.MountInfo, error) { return mounts, nil },
		statfsFn: func(string) (statfsResult, error) {
			return statfsResult{blocks: 1000, bsize: 4096, bfree: 250, bavail: 200}, nil
		},
	}

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if got := reportedMounts(sink); !reflect.DeepEqual(got, []string{"/mnt/a", "/mnt/b"}) {
		t.Errorf("reported %v, want one row per export", got)
	}
}

// The kernel writes a space in a mount point as \040, and a name is any bytes.
func TestCollector_MountPointsAreDecoded(t *testing.T) {
	const onDisk = "/mnt/my disk\xe9"
	sink := &collectortest.Sink{}
	col := &Collector{
		sink: sink, host: "fixture-host",
		mountsFn: func() ([]*procfs.MountInfo, error) {
			return []*procfs.MountInfo{{MountPoint: "/mnt/my\\040disk\xe9", Source: `//nas/a\134b`, FSType: "cifs"}}, nil
		},
		statfsFn: func(path string) (statfsResult, error) {
			if path != onDisk {
				return statfsResult{}, os.ErrNotExist
			}
			return statfsResult{blocks: 1000, bsize: 4096, bfree: 250, bavail: 200}, nil
		},
	}

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	msgs := sink.Messages()
	if len(msgs) != 1 {
		t.Fatal("the filesystem was not reported")
	}
	if f := msgs[0].Filesystems[0]; f.Mountpoint != "/mnt/my disk\uFFFD" || f.Device != `//nas/a\b` {
		t.Errorf("mountpoint %q, device %q", f.Mountpoint, f.Device)
	}
}

func TestCollector(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Skipping test on non-Linux OS")
	}

	sink := &collectortest.Sink{}
	hostID := uuid.New()

	col := New(sink, hostID, "test-host")

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	msgs := sink.Messages()
	if len(msgs) != 1 {
		t.Fatalf("len(messages) = %d, want 1", len(msgs))
	}

	msg := msgs[0]
	if len(msg.Filesystems) == 0 {
		t.Fatalf("len(Filesystems) = 0, want > 0")
	}

	// Verify filesystem metric fields
	fs := msg.Filesystems[0]
	if fs.Host != "test-host" {
		t.Errorf("Host = %s, want test-host", fs.Host)
	}
	if fs.Mountpoint == "" {
		t.Errorf("Mountpoint is empty")
	}
	if fs.FsType == "" {
		t.Errorf("FsType is empty")
	}
	if fs.CapacityBytes == 0 {
		t.Errorf("CapacityBytes is zero")
	}
}

func TestIsRealFilesystem(t *testing.T) {
	tests := []struct {
		fsType string
		want   bool
	}{
		{"ext4", true},
		{"ext3", true},
		{"xfs", true},
		{"btrfs", true},
		{"ntfs", true},
		{"nfs", true},
		{"nfs4", true},
		{"cifs", true},
		{"tmpfs", false},
		{"proc", false},
		{"sysfs", false},
		{"devtmpfs", false},
		{"cgroup", false},
		{"overlay", false},
	}

	for _, tt := range tests {
		t.Run(tt.fsType, func(t *testing.T) {
			got := isRealFilesystem(tt.fsType)
			if got != tt.want {
				t.Errorf("isRealFilesystem(%s) = %v, want %v", tt.fsType, got, tt.want)
			}
		})
	}
}

func TestCollectorName(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Skipping test on non-Linux OS")
	}

	col := New(&collectortest.Sink{}, uuid.New(), "test-host")

	if col.Name() != "filesystem" {
		t.Errorf("Name() = %s, want filesystem", col.Name())
	}
}

// A mount whose server has gone away never answers statfs(2): the syscall
// sleeps in the kernel where cancellation cannot reach it. The scrape must
// still report every other filesystem, the dead mount must not be retried on
// every cycle, and it must come back on its own when the server does.
func TestCollector_StuckMountIsSkippedAndRecovers(t *testing.T) {
	mounts := []*procfs.MountInfo{
		{MountPoint: "/", Source: "/dev/sda1", FSType: "ext4"},
		{MountPoint: "/mnt/nfs", Source: "server:/export", FSType: "nfs4"},
	}
	local := statfsResult{blocks: 1000, bsize: 4096, bfree: 250, bavail: 200, files: 500, ffree: 100, fsidA: 1, fsidB: 2}
	remote := statfsResult{blocks: 2000, bsize: 4096, bfree: 500, bavail: 400, files: 900, ffree: 300, fsidA: 3, fsidB: 4}

	release := make(chan struct{})
	var mu sync.Mutex
	calls := map[string]int{}

	sink := &collectortest.Sink{}
	col := &Collector{
		sink: sink, host: "fixture-host",
		statTimeout: 50 * time.Millisecond,
		mountsFn:    func() ([]*procfs.MountInfo, error) { return mounts, nil },
		statfsFn: func(p string) (statfsResult, error) {
			mu.Lock()
			calls[p]++
			mu.Unlock()
			if p == "/mnt/nfs" {
				<-release // the server is gone: this call never comes back
				return remote, nil
			}
			return local, nil
		},
	}

	// First scrape: the local filesystem is reported even though the remote
	// one is hanging.
	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if got := reportedMounts(sink); !reflect.DeepEqual(got, []string{"/"}) {
		t.Fatalf("first scrape reported %v, want only the local filesystem", got)
	}

	// Second scrape: the dead mount is not stat'ed again.
	sink.Reset()
	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	mu.Lock()
	remoteCalls := calls["/mnt/nfs"]
	mu.Unlock()
	if remoteCalls != 1 {
		t.Errorf("the stuck mount was stat'ed %d times, want 1 — it should be skipped", remoteCalls)
	}

	// The server answers at last: the watcher clears the mount, and the next
	// scrape collects it again without anyone intervening.
	close(release)
	waitUntil(t, func() bool { return !col.isStuck("/mnt/nfs") })

	sink.Reset()
	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if got := reportedMounts(sink); !reflect.DeepEqual(got, []string{"/", "/mnt/nfs"}) {
		t.Errorf("after recovery the scrape reported %v, want both filesystems", got)
	}
}

func reportedMounts(sink *collectortest.Sink) []string {
	var out []string
	for _, m := range sink.Messages() {
		for _, fs := range m.Filesystems {
			out = append(out, fs.Mountpoint)
		}
	}
	sort.Strings(out)
	return out
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition not met within 2s")
}
