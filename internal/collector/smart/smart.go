// Package smart reports per-device SMART disk health (all device classes:
// NVMe, SATA/ATA, SCSI). Off by default; for bare-metal hosts with smartctl.
//
// smartctl needs CAP_DAC_READ_SEARCH to open the root-owned device node,
// CAP_SYS_RAWIO for the ATA passthrough and CAP_SYS_ADMIN for the NVMe admin
// one. The agent holds none of them unless an operator installs the SMART
// drop-in (deploy/systemd/hexcovery-agent-smart.conf).
package smart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/collector/procout"
)

// scannedDevice is one device found by `smartctl --scan-open`, with its raw
// `smartctl -a -j` output.
type scannedDevice struct {
	name       string
	deviceType string
	output     []byte
}

// runner runs smartctl with the given args and returns stdout. smartctl exits
// non-zero on some warnings while still emitting valid JSON, so callers use the
// output even on error (the JSON's own fields signal real failures).
type runner func(ctx context.Context, args ...string) ([]byte, error)

// scan runs smartctl for every device it can open. It fails only when smartctl
// itself cannot be run; a host with no devices yields none.
func scan(ctx context.Context) ([]scannedDevice, error) {
	return scanWith(ctx, execSmartctl)
}

func scanWith(ctx context.Context, run runner) ([]scannedDevice, error) {
	scanOut, err := run(ctx, "--scan-open", "-j")
	if err != nil && len(scanOut) == 0 {
		if errors.Is(err, exec.ErrNotFound) {
			return nil, errors.New("smartctl not found: install smartmontools")
		}
		return nil, fmt.Errorf("smartctl --scan-open: %w", err)
	}
	var found smartScan
	if err := json.Unmarshal(scanOut, &found); err != nil {
		return nil, fmt.Errorf("smartctl --scan-open returned no usable JSON: %w", err)
	}

	devices := make([]scannedDevice, 0, len(found.Devices))
	for _, d := range found.Devices {
		args := []string{"-a", "-j", d.Name}
		if d.Type != "" {
			args = append(args, "-d", d.Type)
		}
		out, err := run(ctx, args...) // non-zero exit still yields usable JSON
		if !json.Valid(out) {
			// The only place smartctl's own words survive: a device it could
			// not open says so here, per device, and without them the disk
			// simply goes missing from the report with no reason anywhere.
			if reason := procout.Reason(err); reason != "" {
				slog.Warn("smart: skipping a device smartctl could not read",
					"device", d.Name, "reason", reason)
			}
			continue
		}
		devices = append(devices, scannedDevice{name: d.Name, deviceType: d.Type, output: out})
	}
	return devices, nil
}

func execSmartctl(ctx context.Context, args ...string) ([]byte, error) {
	return procout.Output(ctx, "smartctl", args...)
}

// neededCaps are the capability bits smartctl needs: CAP_DAC_READ_SEARCH (2)
// opens the root-owned device node, CAP_SYS_RAWIO (17) issues the ATA
// passthrough, CAP_SYS_ADMIN (21) the NVMe admin one.
const neededCaps = 1<<2 | 1<<17 | 1<<21

const missingCapabilitiesAdvice = "smart: the agent cannot reach the disks — it needs " +
	"CAP_DAC_READ_SEARCH, CAP_SYS_RAWIO and CAP_SYS_ADMIN. Install the drop-in at " +
	"/etc/systemd/system/hexcovery-agent.service.d/10-smart.conf, or turn collectors.smart.enabled off"

// hasDeviceCapabilities answers the question at startup, once.
func hasDeviceCapabilities() bool {
	status, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return false
	}
	return childKeepsDeviceCapabilities(string(status), os.Getuid())
}

// childKeepsDeviceCapabilities reports whether the smartctl the agent execs
// will still hold neededCaps. The effective set is the wrong question: file
// capabilities (setcap +ep) put them there and the kernel drops them at execve anyway.
// What crosses an exec is the ambient set, or for root the bounding set, which
// uid 0 regains on its own.
func childKeepsDeviceCapabilities(procStatus string, uid int) bool {
	field := "CapAmb:"
	if uid == 0 {
		field = "CapBnd:"
	}
	set, ok := capabilitySet(procStatus, field)
	return ok && set&neededCaps == neededCaps
}

func capabilitySet(procStatus, field string) (uint64, bool) {
	for _, line := range strings.Split(procStatus, "\n") {
		rest, found := strings.CutPrefix(line, field)
		if !found {
			continue
		}
		set, err := strconv.ParseUint(strings.TrimSpace(rest), 16, 64)
		if err != nil {
			return 0, false
		}
		return set, true
	}
	return 0, false
}

// scanner is swapped out in tests.
type scanner func(ctx context.Context) ([]scannedDevice, error)

// Collector emits one SmartDeviceMetric per device it can read.
type Collector struct {
	sink      collector.Sink
	hostIDBin []byte
	host      string
	scan      scanner

	// privileged records whether smartctl will still hold the device
	// capabilities after execve. Resolved once: nothing grants them at runtime.
	//
	// Asked separately because the scan cannot answer it: without the
	// capabilities `smartctl --scan-open` exits 0 and reports an empty device
	// list, which is indistinguishable from a host that has no disks.
	privileged bool

	// One warning per condition, not one per collection cycle.
	privilegeWarned  bool
	scanFailedWarned bool
	noHealthLogged   map[string]bool
}

// New creates a collector that runs smartctl on every collection.
func New(sink collector.Sink, hostID uuid.UUID, hostname string) *Collector {
	return &Collector{
		sink:           sink,
		hostIDBin:      hostID[:],
		host:           hostname,
		scan:           scan,
		privileged:     hasDeviceCapabilities(),
		noHealthLogged: make(map[string]bool),
	}
}

func (c *Collector) Name() string { return "smart" }

// Collect scans the disks and emits what it found. The scan runs inline: the
// registry already gives every collector a deadline, drops a tick whose
// predecessor is still running, and names the collector that stopped returning
// — so a smartctl parked in an uninterruptible ioctl costs one stuck goroutine
// and skipped cycles, not a wedged agent.
func (c *Collector) Collect(ctx context.Context) error {
	if !c.privileged && !c.privilegeWarned {
		slog.Warn(missingCapabilitiesAdvice, "docs", "https://docs.hexcovery.com/data-collection/agent-linux/")
		c.privilegeWarned = true
	}

	scanned, err := c.scan(ctx)
	if err != nil {
		if !c.scanFailedWarned {
			slog.Warn("smart: cannot read disk health", "err", err, "reason", procout.Reason(err))
			c.scanFailedWarned = true
		}
		return nil
	}
	c.scanFailedWarned = false

	now := time.Now().UnixNano()
	devices := make([]*ingestpb.SmartDeviceMetric, 0, len(scanned))
	for _, d := range scanned {
		dev, err := parseSmartDevice(now, c.hostIDBin, c.host, d.deviceType, d.output)
		if errors.Is(err, errNoSmartHealth) && !c.noHealthLogged[d.name] {
			slog.Info("smart: device does not report SMART health (a virtual disk?), skipped", "device", d.name)
			c.noHealthLogged[d.name] = true
		}
		if err == nil {
			devices = append(devices, dev)
		}
	}
	if len(devices) == 0 {
		return nil
	}
	c.sink.Send(&collector.Message{Smart: devices})
	return nil
}

// --- smartctl -j JSON (subset we consume) ---------------------------------

type smartScan struct {
	Devices []struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Protocol string `json:"protocol"`
	} `json:"devices"`
}

type smartInfo struct {
	Device struct {
		Name     string `json:"name"`
		Protocol string `json:"protocol"`
	} `json:"device"`
	ModelName    string `json:"model_name"`
	SerialNumber string `json:"serial_number"`
	SmartStatus  *struct {
		Passed bool `json:"passed"`
	} `json:"smart_status"`
	Temperature struct {
		Current *int32 `json:"current"`
	} `json:"temperature"`
	PowerOnTime struct {
		Hours *uint32 `json:"hours"`
	} `json:"power_on_time"`
	PowerCycleCount *uint32 `json:"power_cycle_count"`
	NVMeHealth      *struct {
		AvailableSpare          *uint32 `json:"available_spare"`
		AvailableSpareThreshold *uint32 `json:"available_spare_threshold"`
		PercentageUsed          *uint32 `json:"percentage_used"`
		CriticalWarning         *uint32 `json:"critical_warning"`
		MediaErrors             *uint64 `json:"media_errors"`
		UnsafeShutdowns         *uint64 `json:"unsafe_shutdowns"`
	} `json:"nvme_smart_health_information_log"`
	ATAAttributes *struct {
		Table []struct {
			ID   int    `json:"id"`
			Name string `json:"name"`
			Raw  struct {
				Value  uint64 `json:"value"`
				String string `json:"string"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
}

// ATA SMART attribute ids we promote to typed columns.
const (
	ataReallocatedSectorCt   = 5
	ataCurrentPendingSector  = 197
	ataOfflineUncorrectable  = 198
	maxSmartVendorAttributes = 64 // cap the schemaless Map
)

// errNoSmartHealth marks a device smartctl can open but that reports no overall
// health — a virtual disk, or SMART switched off on the drive. Like
// smartctl_exporter, such a device is left out rather than reported as failing.
var errNoSmartHealth = errors.New("no SMART health status")

// parseSmartDevice builds a SmartDeviceMetric from one `smartctl -a -j` output.
func parseSmartDevice(now int64, hostIDBin []byte, host, deviceType string, raw []byte) (*ingestpb.SmartDeviceMetric, error) {
	var info smartInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return nil, err
	}
	if info.SmartStatus == nil {
		return nil, errNoSmartHealth
	}

	dev := &ingestpb.SmartDeviceMetric{
		HostId:            hostIDBin,
		TimestampUnixNano: now,
		Host:              host,
		Device:            info.Device.Name,
		DeviceType:        deviceType,
		Protocol:          info.Device.Protocol,
		Model:             info.ModelName,
		Serial:            info.SerialNumber,
		HealthOk:          info.SmartStatus.Passed,
		TemperatureC:      info.Temperature.Current,
		PowerOnHours:      info.PowerOnTime.Hours,
		PowerCycles:       info.PowerCycleCount,
	}

	if h := info.NVMeHealth; h != nil {
		dev.AvailableSpare = h.AvailableSpare
		dev.AvailableSpareThreshold = h.AvailableSpareThreshold
		dev.PercentageUsed = h.PercentageUsed
		dev.CriticalWarning = h.CriticalWarning
		dev.MediaErrors = h.MediaErrors
		dev.UnsafeShutdowns = h.UnsafeShutdowns
	}

	if a := info.ATAAttributes; a != nil {
		attrs := make(map[string]string)
		for _, row := range a.Table {
			switch row.ID {
			case ataReallocatedSectorCt:
				dev.ReallocatedSectors = u64ptr(row.Raw.Value)
			case ataCurrentPendingSector:
				dev.PendingSectors = u64ptr(row.Raw.Value)
			case ataOfflineUncorrectable:
				dev.UncorrectableSectors = u64ptr(row.Raw.Value)
			}
			if row.Name != "" && len(attrs) < maxSmartVendorAttributes {
				attrs[row.Name] = row.Raw.String
			}
		}
		if len(attrs) > 0 {
			dev.Attributes = attrs
		}
	}

	return dev, nil
}

func u64ptr(v uint64) *uint64 { return &v }
