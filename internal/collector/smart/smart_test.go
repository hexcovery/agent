package smart

import (
	"context"
	"errors"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/collector/collectortest"
)

// countingHandler records the warnings a collector emits, so a test can assert
// that a condition is reported once rather than on every cycle.
type countingHandler struct {
	mu      sync.Mutex
	records []string
}

func (h *countingHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *countingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, r.Message)
	h.mu.Unlock()
	return nil
}

func (h *countingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *countingHandler) WithGroup(string) slog.Handler      { return h }

func (h *countingHandler) count(substring string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, msg := range h.records {
		if strings.Contains(msg, substring) {
			n++
		}
	}
	return n
}

// captureLogs redirects slog for the duration of one test.
func captureLogs(t *testing.T) *countingHandler {
	t.Helper()
	h := &countingHandler{}
	previous := slog.Default()
	slog.SetDefault(slog.New(h))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return h
}

const nvmeJSON = `{
  "device": {"name": "/dev/nvme0", "protocol": "NVMe"},
  "model_name": "Samsung SSD 980", "serial_number": "S1",
  "smart_status": {"passed": true},
  "temperature": {"current": 41},
  "power_on_time": {"hours": 1200}, "power_cycle_count": 42,
  "nvme_smart_health_information_log": {
    "available_spare": 98, "available_spare_threshold": 10,
    "percentage_used": 3, "critical_warning": 0,
    "media_errors": 0, "unsafe_shutdowns": 5
  }
}`

const sataJSON = `{
  "device": {"name": "/dev/sda", "protocol": "ATA"},
  "model_name": "WDC", "serial_number": "S2",
  "smart_status": {"passed": false},
  "temperature": {"current": 38},
  "ata_smart_attributes": {"table": [
    {"id": 5, "name": "Reallocated_Sector_Ct", "raw": {"value": 12, "string": "12"}},
    {"id": 197, "name": "Current_Pending_Sector", "raw": {"value": 3, "string": "3"}},
    {"id": 198, "name": "Offline_Uncorrectable", "raw": {"value": 1, "string": "1"}}
  ]}
}`

// A virtual machine's block volume: the hypervisor exposes no SMART, so there is
// no smart_status to read.
const virtualDiskJSON = `{
  "device": {"name": "/dev/sda", "info_name": "/dev/sda", "type": "scsi", "protocol": "SCSI"},
  "scsi_vendor": "ACME", "scsi_product": "volume", "scsi_model_name": "ACME volume",
  "user_capacity": {"blocks": 19531250, "bytes": 10000000000},
  "smart_support": {"available": false},
  "temperature": {"current": 0, "drive_trip": 0}
}`

const scanJSON = `{"devices": [
  {"name": "/dev/nvme0", "type": "nvme", "protocol": "NVMe"},
  {"name": "/dev/sda", "type": "sat", "protocol": "ATA"}
]}`

func TestParseSmartDevice_NVMe(t *testing.T) {
	d, err := parseSmartDevice(1, nil, "h", "nvme", []byte(nvmeJSON))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if !d.HealthOk || d.Protocol != "NVMe" || d.Model != "Samsung SSD 980" {
		t.Errorf("core fields wrong: %+v", d)
	}
	if d.AvailableSpare == nil || *d.AvailableSpare != 98 {
		t.Errorf("available_spare not parsed")
	}
	if d.PercentageUsed == nil || *d.PercentageUsed != 3 {
		t.Errorf("percentage_used not parsed")
	}
	if d.TemperatureC == nil || *d.TemperatureC != 41 {
		t.Errorf("temperature not parsed")
	}
	// ATA-only fields stay nil on an NVMe device.
	if d.ReallocatedSectors != nil {
		t.Errorf("NVMe must not carry ATA reallocated_sectors")
	}
}

func TestParseSmartDevice_SATA(t *testing.T) {
	d, err := parseSmartDevice(1, nil, "h", "sat", []byte(sataJSON))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if d.HealthOk {
		t.Error("smart_status.passed=false must map to HealthOk=false")
	}
	if d.ReallocatedSectors == nil || *d.ReallocatedSectors != 12 {
		t.Errorf("reallocated_sectors (attr 5) not promoted")
	}
	if d.PendingSectors == nil || *d.PendingSectors != 3 {
		t.Errorf("pending_sectors (attr 197) not promoted")
	}
	if d.UncorrectableSectors == nil || *d.UncorrectableSectors != 1 {
		t.Errorf("uncorrectable_sectors (attr 198) not promoted")
	}
	if d.Attributes["Reallocated_Sector_Ct"] != "12" {
		t.Errorf("vendor attribute map not populated: %v", d.Attributes)
	}
}

// A disk that cannot report its health has none to report: it is not a disk
// that failed its check.
func TestParseSmartDevice_NoSmartStatusIsNotAFailure(t *testing.T) {
	if d, err := parseSmartDevice(1, nil, "h", "scsi", []byte(virtualDiskJSON)); !errors.Is(err, errNoSmartHealth) {
		t.Fatalf("a disk without SMART must not be reported, got %+v, %v", d, err)
	}
}

func TestCollect_SkipsDisksWithoutSmartAndSaysSoOnce(t *testing.T) {
	logs := captureLogs(t)
	sink := &collectortest.Sink{}
	col := newTestCollector(sink, func(context.Context) ([]scannedDevice, error) {
		return []scannedDevice{
			{name: "/dev/nvme0", deviceType: "nvme", output: []byte(nvmeJSON)},
			{name: "/dev/sda", deviceType: "scsi", output: []byte(virtualDiskJSON)},
		}, nil
	})

	for range 3 {
		if err := col.Collect(context.Background()); err != nil {
			t.Fatalf("Collect: %v", err)
		}
	}
	for _, m := range sink.Messages() {
		if len(m.Smart) != 1 || m.Smart[0].Device != "/dev/nvme0" {
			t.Fatalf("want only the NVMe disk reported, got %+v", m.Smart)
		}
	}
	if n := logs.count("does not report SMART health"); n != 1 {
		t.Errorf("said %d times that /dev/sda has no SMART, want exactly 1", n)
	}
}

func fakeSmartctl(_ context.Context, args ...string) ([]byte, error) {
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "--scan-open"):
		return []byte(scanJSON), nil
	case strings.Contains(joined, "/dev/nvme0"):
		return []byte(nvmeJSON), nil
	case strings.Contains(joined, "/dev/sda"):
		return []byte(sataJSON), nil
	}
	return nil, nil
}

func TestScan_CollectsEveryDevice(t *testing.T) {
	devices, err := scanWith(context.Background(), fakeSmartctl)
	if err != nil {
		t.Fatalf("scan: %v", err)
	}
	if len(devices) != 2 || devices[0].name != "/dev/nvme0" || devices[1].deviceType != "sat" {
		t.Fatalf("devices = %+v, want nvme0 + sda", devices)
	}
}

// The scan fails loudly when smartctl cannot run at all, so the journal says
// what is missing instead of the agent silently reporting nothing.
func TestScan_NoSmartctl(t *testing.T) {
	_, err := scanWith(context.Background(), func(_ context.Context, _ ...string) ([]byte, error) {
		return nil, exec.ErrNotFound
	})
	if err == nil || !strings.Contains(err.Error(), "smartmontools") {
		t.Fatalf("scan without smartctl = %v, want an error naming smartmontools", err)
	}
}

// newTestCollector builds a collector whose scan is the given function and
// whose privilege check is satisfied, so a test exercises one thing at a time.
func newTestCollector(sink collector.Sink, scan scanner) *Collector {
	c := New(sink, uuid.New(), "fixture-host")
	c.scan = scan
	c.privileged = true
	return c
}

func TestCollect_EmitsEveryDevice(t *testing.T) {
	sink := &collectortest.Sink{}
	col := newTestCollector(sink, func(ctx context.Context) ([]scannedDevice, error) {
		return scanWith(ctx, fakeSmartctl)
	})

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(sink.Messages()) != 1 || len(sink.Messages()[0].Smart) != 2 {
		t.Fatalf("expected 1 message with 2 devices, got %+v", sink.Messages())
	}
	if got := sink.Messages()[0].Smart[1]; got.Device != "/dev/sda" || got.DeviceType != "sat" || got.HealthOk {
		t.Errorf("sda device = %+v, want the parsed SATA snapshot", got)
	}
}

// A scan that keeps failing is one operator-facing line, not one per cycle.
func TestCollect_ScanFailureEmitsNothingAndWarnsOnce(t *testing.T) {
	logs := captureLogs(t)
	sink := &collectortest.Sink{}
	col := newTestCollector(sink, func(context.Context) ([]scannedDevice, error) {
		return nil, errors.New("smartctl not found: install smartmontools")
	})

	for range 3 {
		if err := col.Collect(context.Background()); err != nil {
			t.Fatalf("Collect: %v", err)
		}
	}
	if len(sink.Messages()) != 0 {
		t.Errorf("a failed scan must emit nothing, got %d messages", len(sink.Messages()))
	}
	if n := logs.count("cannot read disk health"); n != 1 {
		t.Errorf("warned %d times about a failing scan, want exactly 1", n)
	}
}

// smartctl on a dying drive parks in an ioctl the kernel will not interrupt.
// Collect has to come back when its deadline passes so the registry can say
// which collector is stuck, rather than holding the tick for ever.
func TestCollect_ReturnsWhenTheDeadlinePasses(t *testing.T) {
	sink := &collectortest.Sink{}
	col := newTestCollector(sink, func(ctx context.Context) ([]scannedDevice, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- col.Collect(ctx) }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Collect: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Collect did not return when its context expired")
	}
	if len(sink.Messages()) != 0 {
		t.Errorf("a scan that never finished must emit nothing, got %d", len(sink.Messages()))
	}
}

func noDevices(context.Context) ([]scannedDevice, error) { return nil, nil }

// A host with no disks is not a misconfiguration: no devices, no message, no
// warning.
func TestCollect_NoDevicesIsSilent(t *testing.T) {
	logs := captureLogs(t)
	sink := &collectortest.Sink{}
	col := newTestCollector(sink, noDevices)

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(sink.Messages()) != 0 {
		t.Errorf("no devices must emit nothing, got %d messages", len(sink.Messages()))
	}
	if n := len(logs.records); n != 0 {
		t.Errorf("a host with no disks logged %d times: %v", n, logs.records)
	}
}

// Without the capabilities the agent says so once, naming what to install —
// otherwise the only symptom is a collector that reports nothing for ever.
func TestCollect_WithoutCapabilitiesWarnsOnceAndNamesTheFix(t *testing.T) {
	logs := captureLogs(t)
	sink := &collectortest.Sink{}
	col := New(sink, uuid.New(), "h")
	col.privileged = false
	col.scan = noDevices

	for range 3 {
		if err := col.Collect(context.Background()); err != nil {
			t.Fatalf("Collect: %v", err)
		}
	}
	if n := logs.count("cannot reach the disks"); n != 1 {
		t.Fatalf("warned %d times about the missing capabilities, want exactly 1", n)
	}
	if logs.count("10-smart.conf") != 1 {
		t.Errorf("the warning does not name the drop-in: %v", logs.records)
	}
}

// The question is not what the agent holds but what smartctl still holds after
// execve, which is the ambient set — except for root, which regains everything
// the bounding set allows.
func TestChildKeepsDeviceCapabilities(t *testing.T) {
	const (
		ambient = "CapInh:\t0000000000000000\nCapPrm:\t0000000000220004\n" +
			"CapEff:\t0000000000220004\nCapBnd:\t000001ffffffffff\nCapAmb:\t0000000000220004\n"
		fileCapsOnly = "CapInh:\t0000000000000000\nCapPrm:\t0000000000220004\n" +
			"CapEff:\t0000000000220004\nCapBnd:\t000001ffffffffff\nCapAmb:\t0000000000000000\n"
		rootStatus = "CapInh:\t0000000000000000\nCapPrm:\t000001ffffffffff\n" +
			"CapEff:\t000001ffffffffff\nCapBnd:\t000001ffffffffff\nCapAmb:\t0000000000000000\n"
		unprivileged = "CapInh:\t0000000000000000\nCapPrm:\t0000000000000000\n" +
			"CapEff:\t0000000000000000\nCapBnd:\t0000000000000000\nCapAmb:\t0000000000000000\n"
		rootBounded = "CapInh:\t0000000000000000\nCapPrm:\t000001ffffffffff\n" +
			"CapEff:\t000001ffffffffff\nCapBnd:\t0000000000000004\nCapAmb:\t0000000000000000\n"
	)

	tests := []struct {
		name   string
		status string
		uid    int
		want   bool
	}{
		{"ambient capabilities", ambient, 1000, true},
		{"file capabilities do not survive execve", fileCapsOnly, 1000, false},
		{"root regains them from the bounding set", rootStatus, 0, true},
		{"root cannot exceed its bounding set", rootBounded, 0, false},
		{"plain unprivileged process", unprivileged, 1000, false},
		{"unreadable status", "", 1000, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := childKeepsDeviceCapabilities(tt.status, tt.uid); got != tt.want {
				t.Errorf("childKeepsDeviceCapabilities = %v, want %v", got, tt.want)
			}
		})
	}
}
