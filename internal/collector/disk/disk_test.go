package disk

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/google/uuid"
	"github.com/prometheus/procfs/blockdevice"

	"github.com/hexcovery/agent/internal/collector/collectortest"
)

func TestCollector(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Skipping test on non-Linux OS")
	}

	sink := &collectortest.Sink{}
	hostID := uuid.New()

	col, err := New(sink, hostID, "test-host", "")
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
	if len(msg.Disks) == 0 {
		t.Fatalf("len(Disks) = 0, want > 0")
	}

	// Verify disk metric fields
	disk := msg.Disks[0]
	if disk.Host != "test-host" {
		t.Errorf("Host = %s, want test-host", disk.Host)
	}
	if disk.Device == "" {
		t.Errorf("Device is empty")
	}
	if disk.TimestampUnixNano == 0 {
		t.Errorf("TimestampUnixNano is zero")
	}
}

// Under a host root the collector reads <root>/proc/diskstats and <root>/sys.
func TestNew_HostRoot(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"proc", "sys"} {
		abs, err := filepath.Abs(filepath.Join("testdata", dir))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(abs, filepath.Join(root, dir)); err != nil {
			t.Fatal(err)
		}
	}
	sink := &collectortest.Sink{}
	col, err := New(sink, uuid.New(), "node-a", root)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if got := len(sink.Messages()[0].Disks); got != 2 {
		t.Errorf("disks = %d, want the fixture's 2 whole disks", got)
	}
}

// TestCollector_Fixtures parses a fixture /proc/diskstats and asserts the exact
// emitted DiskMetrics cross-platform: only whole disks are kept (sda, dm-0;
// the sda1 partition is dropped) and sectors are converted to bytes (×512).
func TestCollector_Fixtures(t *testing.T) {
	fs, err := blockdevice.NewFS("testdata/proc", "testdata/sys")
	if err != nil {
		t.Fatalf("open fixture blockdevice fs: %v", err)
	}
	sink := &collectortest.Sink{}
	col := newWithFS(sink, uuid.New(), "fixture-host", fs)

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	msgs := sink.Messages()
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}
	byDev := map[string]*struct{ rb, wb, rc, wc uint64 }{}
	for _, d := range msgs[0].Disks {
		byDev[d.Device] = &struct{ rb, wb, rc, wc uint64 }{d.ReadBytes, d.WriteBytes, d.ReadsCompleted, d.WritesCompleted}
	}
	if _, ok := byDev["sda1"]; ok {
		t.Error("sda1 partition should be filtered out (not a whole disk)")
	}
	if len(byDev) != 2 {
		t.Fatalf("expected 2 whole disks (sda, dm-0), got %d: %v", len(byDev), msgs[0].Disks)
	}
	sda := byDev["sda"]
	if sda == nil {
		t.Fatal("sda missing")
	}
	if sda.rb != 80000*512 || sda.wb != 40000*512 {
		t.Errorf("sda bytes = r%d/w%d, want r%d/w%d (sectors×512)", sda.rb, sda.wb, 80000*512, 40000*512)
	}
	if sda.rc != 1000 || sda.wc != 500 {
		t.Errorf("sda ops = r%d/w%d, want r1000/w500", sda.rc, sda.wc)
	}
}

// The fixture is a kernel before 4.18, without discards, and a first sample has
// no latency.
func TestCollector_AbsentWithoutASource(t *testing.T) {
	fs, err := blockdevice.NewFS("testdata/proc", "testdata/sys")
	if err != nil {
		t.Fatalf("open fixture blockdevice fs: %v", err)
	}
	sink := &collectortest.Sink{}
	if err := newWithFS(sink, uuid.New(), "fixture-host", fs).Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, d := range sink.Messages()[0].Disks {
		if d.DiscardsCompleted != nil || d.DiscardBytes != nil || d.ReadLatencyMs != nil || d.WriteLatencyMs != nil {
			t.Errorf("%s: discards or latency reported without a source: %+v", d.Device, d)
		}
	}
}

// TestLatencyDeltas asserts average per-op service latency is time/ops over the
// scrape delta, and absent when the delta says nothing.
func TestLatencyDeltas(t *testing.T) {
	tests := []struct {
		name         string
		prev, cur    devStats
		wantR, wantW *float32
	}{
		{
			name: "normal",
			// +100ms over +10 read ops = 10ms/op; +60ms over +6 write ops = 10ms/op
			prev:  devStats{readTicks: 1000, readIOs: 100, writeTicks: 500, writeIOs: 50},
			cur:   devStats{readTicks: 1100, readIOs: 110, writeTicks: 560, writeIOs: 56},
			wantR: new(float32(10)), wantW: new(float32(10)),
		},
		{
			name: "no ops in interval",
			prev: devStats{readTicks: 1000, readIOs: 100, writeTicks: 500, writeIOs: 50},
			cur:  devStats{readTicks: 1100, readIOs: 100, writeTicks: 560, writeIOs: 50},
		},
		{
			name: "first sample (zero prev)",
			prev: devStats{},
			cur:  devStats{readTicks: 1100, readIOs: 110, writeTicks: 560, writeIOs: 56},
		},
		{
			name: "counter reset (cur < prev)",
			prev: devStats{readTicks: 5000, readIOs: 500, writeTicks: 5000, writeIOs: 500},
			cur:  devStats{readTicks: 100, readIOs: 510, writeTicks: 100, writeIOs: 510},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotR, gotW := latencyDeltas(tt.prev, tt.cur)
			if !reflect.DeepEqual(gotR, tt.wantR) || !reflect.DeepEqual(gotW, tt.wantW) {
				t.Errorf("read known = %t, write known = %t, want %t and %t with the expected values",
					gotR != nil, gotW != nil, tt.wantR != nil, tt.wantW != nil)
			}
		})
	}
}

// TestCollector_Discards parses a diskstats fixture that includes the discard
// columns (kernel 4.18+) and asserts they are emitted (sectors ×512 = bytes).
func TestCollector_Discards(t *testing.T) {
	fs, err := blockdevice.NewFS("testdata_discard/proc", "testdata_discard/sys")
	if err != nil {
		t.Fatalf("open fixture blockdevice fs: %v", err)
	}
	sink := &collectortest.Sink{}
	col := newWithFS(sink, uuid.New(), "fixture-host", fs)

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	msgs := sink.Messages()
	if len(msgs) != 1 || len(msgs[0].Disks) != 1 {
		t.Fatalf("expected 1 disk metric, got %+v", msgs)
	}
	sda := msgs[0].Disks[0]
	if sda.GetDiscardsCompleted() != 300 {
		t.Errorf("DiscardsCompleted = %d, want 300", sda.GetDiscardsCompleted())
	}
	if sda.GetDiscardBytes() != 4000*512 {
		t.Errorf("DiscardBytes = %d, want %d (sectors×512)", sda.GetDiscardBytes(), 4000*512)
	}
}

func TestIsWholeDisk(t *testing.T) {
	tests := []struct {
		device string
		want   bool
	}{
		// Whole-disk devices we keep.
		{"sda", true},
		{"sdb", true},
		{"vda", true},
		{"xvdb", true},
		{"hda", true},
		{"nvme0n1", true},
		{"nvme1n1", true},
		{"mmcblk0", true}, // eMMC
		{"dm-0", true},
		{"md0", true},     // mdraid array
		{"md127", true},   // mdraid auto-named
		{"md_home", true}, // mdraid array with a name
		{"md_d0", true},
		{"nbd0", true}, // network block device

		// Partitions are skipped.
		{"sda1", false},
		{"sdb2", false},
		{"vda1", false},
		{"nvme0n1p1", false},
		{"nvme0n1p2", false},
		{"mmcblk0p1", false},
		{"md0p1", false},
		{"md_home1", false},
		{"md_d0p1", false},

		// Non-disk devices we don't want metrics for.
		{"loop0", false},
		{"ram0", false},
		{"sr0", false}, // CD-ROM
		{"", false},
	}

	for _, tt := range tests {
		t.Run(tt.device, func(t *testing.T) {
			got := isWholeDisk(tt.device)
			if got != tt.want {
				t.Errorf("isWholeDisk(%q) = %v, want %v", tt.device, got, tt.want)
			}
		})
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

	if col.Name() != "disk" {
		t.Errorf("Name() = %s, want disk", col.Name())
	}
}
