// Package sensors collects host temperature readings from sysfs thermal zones
// and hwmon chips.
package sensors

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"

	"github.com/hexcovery/agent/internal/collector"
)

// sensorType is the only reading kind we emit: temperature.
const sensorType = "temp"

// Collector reads temperature sensors from sysfs.
type Collector struct {
	sink      collector.Sink
	hostIDBin []byte
	host      string

	// thermalRoot and hwmonRoot are the sysfs roots, injectable for tests.
	// Defaults: /sys/class/thermal and /sys/class/hwmon.
	thermalRoot string
	hwmonRoot   string
}

// New creates a sensors collector reading the live sysfs.
func New(sink collector.Sink, hostID uuid.UUID, hostname string) *Collector {
	return newWithRoots(sink, hostID, hostname, "/sys/class/thermal", "/sys/class/hwmon")
}

// newWithRoots builds a collector over arbitrary sysfs roots (test seam).
func newWithRoots(sink collector.Sink, hostID uuid.UUID, hostname, thermalRoot, hwmonRoot string) *Collector {
	return &Collector{
		sink:        sink,
		hostIDBin:   hostID[:],
		host:        hostname,
		thermalRoot: thermalRoot,
		hwmonRoot:   hwmonRoot,
	}
}

// Name returns the collector name.
func (c *Collector) Name() string { return "sensors" }

// Collect reads thermal zones (and hwmon temps) and emits one HostSensorMetric per
// reading. Absent sysfs trees are not an error: a host with no exposed sensors
// simply produces no metrics.
func (c *Collector) Collect(ctx context.Context) error {
	now := time.Now().UnixNano()

	var metrics []*ingestpb.HostSensorMetric
	metrics = append(metrics, c.readThermalZones(now)...)
	metrics = append(metrics, c.readHwmon(now)...)

	if len(metrics) == 0 {
		return nil
	}
	c.sink.Send(&collector.Message{Sensors: metrics})
	return nil
}

// readThermalZones reads /sys/class/thermal/thermal_zone*/temp (millidegree C)
// using the zone's `type` file as the sensor name.
func (c *Collector) readThermalZones(now int64) []*ingestpb.HostSensorMetric {
	zones, err := filepath.Glob(filepath.Join(c.thermalRoot, "thermal_zone*"))
	if err != nil {
		return nil
	}

	var out []*ingestpb.HostSensorMetric
	for _, zone := range zones {
		tempC, ok := readMilliDegrees(filepath.Join(zone, "temp"))
		if !ok {
			continue
		}
		name := readTrimmed(filepath.Join(zone, "type"))
		if name == "" {
			name = filepath.Base(zone)
		}
		out = append(out, c.sensor(now, filepath.Base(zone), name, tempC))
	}
	return out
}

// readHwmon reads temp*_input files under /sys/class/hwmon/hwmon*/. The chip is
// the hwmon's `name` file; each tempN gets its `tempN_label` if present,
// otherwise "tempN".
func (c *Collector) readHwmon(now int64) []*ingestpb.HostSensorMetric {
	chips, err := filepath.Glob(filepath.Join(c.hwmonRoot, "hwmon*"))
	if err != nil {
		return nil
	}
	names := chipNames(chips)

	var out []*ingestpb.HostSensorMetric
	for i, chipDir := range chips {
		chip := names[i]
		inputs, err := filepath.Glob(filepath.Join(chipDir, "temp*_input"))
		if err != nil {
			continue
		}
		for _, input := range inputs {
			tempC, ok := readMilliDegrees(input)
			if !ok {
				continue
			}
			out = append(out, c.sensor(now, chip, hwmonSensorName(input), tempC))
		}
	}
	return out
}

// chipNames names each hwmon after its `name` file, followed by its device where
// several share one: "nvme nvme0" and "nvme nvme1", "coretemp coretemp.1".
func chipNames(dirs []string) []string {
	names := make([]string, len(dirs))
	count := map[string]int{}
	for i, dir := range dirs {
		names[i] = readTrimmed(filepath.Join(dir, "name"))
		if names[i] == "" {
			names[i] = filepath.Base(dir)
		}
		count[names[i]]++
	}
	for i, dir := range dirs {
		if count[names[i]] < 2 {
			continue
		}
		device := filepath.Base(dir)
		if target, err := os.Readlink(filepath.Join(dir, "device")); err == nil {
			device = filepath.Base(target)
		}
		names[i] += " " + device
	}
	return names
}

// sensor builds one temperature HostSensorMetric row.
func (c *Collector) sensor(now int64, chip, name string, value float64) *ingestpb.HostSensorMetric {
	return &ingestpb.HostSensorMetric{
		HostId:            c.hostIDBin,
		TimestampUnixNano: now,
		Host:              c.host,
		Chip:              chip,
		Sensor:            name,
		Type:              sensorType,
		Value:             value,
	}
}

// hwmonSensorName resolves "tempN" from a ".../tempN_input" path, preferring
// the sibling "tempN_label" file when it exists.
func hwmonSensorName(inputPath string) string {
	base := filepath.Base(inputPath)             // "temp1_input"
	prefix := strings.TrimSuffix(base, "_input") // "temp1"
	if label := readTrimmed(strings.TrimSuffix(inputPath, "_input") + "_label"); label != "" {
		return label
	}
	return prefix
}

// readMilliDegrees reads a sysfs temperature file (millidegree Celsius) and
// returns degrees C. ok=false on read or parse error.
func readMilliDegrees(path string) (float64, bool) {
	data, err := os.ReadFile(filepath.Clean(path)) //#nosec G304 -- sysfs roots are operator-controlled, leaf names are fixed
	if err != nil {
		return 0, false
	}
	milli, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, false
	}
	return float64(milli) / 1000.0, true
}

// readTrimmed reads a small sysfs file and returns its trimmed contents, or ""
// on error.
func readTrimmed(path string) string {
	data, err := os.ReadFile(filepath.Clean(path)) //#nosec G304 -- sysfs roots are operator-controlled, leaf names are fixed
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}
