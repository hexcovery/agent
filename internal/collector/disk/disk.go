package disk

import (
	"context"
	"fmt"
	"regexp"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	"github.com/prometheus/procfs/blockdevice"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/hostroot"
	"github.com/hexcovery/agent/internal/safeconv"
)

// Collector collects disk I/O metrics.
type Collector struct {
	sink      collector.Sink
	hostIDBin []byte
	host      string
	fs        blockdevice.FS

	// prevStats holds the previous scrape's per-device counters, keyed by
	// device name, so we can derive average service latency from the
	// time/ops deltas between two consecutive scrapes.
	prevStats map[string]devStats
}

// devStats is the subset of a device's cumulative counters needed to derive
// per-op latency between scrapes.
type devStats struct {
	readTicks  uint64
	readIOs    uint64
	writeTicks uint64
	writeIOs   uint64
}

// New creates a new disk metrics collector reading the live /proc + /sys under
// hostRoot ("" for the agent's own).
func New(sink collector.Sink, hostID uuid.UUID, host, hostRoot string) (*Collector, error) {
	proc, sys := hostroot.Path(hostRoot, "proc"), hostroot.Path(hostRoot, "sys")
	fs, err := blockdevice.NewFS(proc, sys)
	if err != nil {
		return nil, fmt.Errorf("open blockdevice at %s and %s: %w", proc, sys, err)
	}
	return newWithFS(sink, hostID, host, fs), nil
}

// newWithFS builds a collector over an arbitrary blockdevice FS so tests can
// point at a fixture /proc tree (blockdevice.NewFS) and assert parsed values.
func newWithFS(sink collector.Sink, hostID uuid.UUID, host string, fs blockdevice.FS) *Collector {
	return &Collector{
		sink:      sink,
		hostIDBin: hostID[:],
		host:      host,
		fs:        fs,
		prevStats: make(map[string]devStats),
	}
}

// Name returns the collector name.
func (c *Collector) Name() string {
	return "disk"
}

// Collect gathers disk metrics and sends them to the sink.
func (c *Collector) Collect(ctx context.Context) error {
	diskStats, err := c.fs.ProcDiskstats()
	if err != nil {
		return fmt.Errorf("read diskstats: %w", err)
	}

	now := time.Now()
	hostID := c.hostIDBin

	metrics := make([]*ingestpb.DiskMetric, 0, len(diskStats))
	curStats := make(map[string]devStats, len(diskStats))

	for i := range diskStats {
		stat := &diskStats[i]
		// Only real whole-disk devices: partitions, loop, ram and CD-ROM
		// devices are skipped. An allowlist by name pattern, because a
		// "name ends with a digit" rule mis-classifies mmcblk0 as a partition.
		if !isWholeDisk(stat.DeviceName) {
			continue
		}

		cur := devStats{
			readTicks:  stat.ReadTicks,
			readIOs:    stat.ReadIOs,
			writeTicks: stat.WriteTicks,
			writeIOs:   stat.WriteIOs,
		}
		curStats[stat.DeviceName] = cur

		readLat, writeLat := latencyDeltas(c.prevStats[stat.DeviceName], cur)

		m := &ingestpb.DiskMetric{
			HostId:            hostID,
			TimestampUnixNano: now.UnixNano(),
			Host:              c.host,
			Device:            stat.DeviceName,

			// Read I/O
			ReadsCompleted: stat.ReadIOs,
			ReadsMerged:    stat.ReadMerges,
			ReadBytes:      stat.ReadSectors * 512, // sectors are 512 bytes
			ReadTimeMs:     stat.ReadTicks,

			// Write I/O
			WritesCompleted: stat.WriteIOs,
			WritesMerged:    stat.WriteMerges,
			WriteBytes:      stat.WriteSectors * 512,
			WriteTimeMs:     stat.WriteTicks,

			// Queue
			IoInProgress:     safeconv.U32(stat.IOsInProgress),
			IoTimeMs:         stat.IOsTotalTicks,
			WeightedIoTimeMs: stat.WeightedIOTicks,

			// Average service latency per op (ms), from the deltas above.
			ReadLatencyMs:  readLat,
			WriteLatencyMs: writeLat,
		}
		if stat.IoStatsCount >= diskstatsFieldsWithDiscards {
			m.DiscardsCompleted = new(stat.DiscardIOs)
			m.DiscardBytes = new(stat.DiscardSectors * 512)
		}
		metrics = append(metrics, m)
	}

	c.prevStats = curStats

	if len(metrics) > 0 {
		c.sink.Send(&collector.Message{
			Disks: metrics,
		})
	}

	return nil
}

// diskstatsFieldsWithDiscards is how many fields a /proc/diskstats line has from
// Linux 4.18 on, when the discard counters were added.
const diskstatsFieldsWithDiscards = 18

// latencyDeltas derives average per-op service latency (ms) from the change in
// accumulated I/O time over the change in completed ops between two scrapes.
//
// Returns nil for:
//   - the first sample of a device (prev is the zero value): the cumulative
//     counters have no baseline, so a ratio would be a misleading
//     since-boot average rather than an interval latency.
//   - no completed ops in the interval (divide-by-zero).
//   - a counter reset where cur < prev (device re-enumerated / wrapped).
func latencyDeltas(prev, cur devStats) (readMs, writeMs *float32) {
	if prev == (devStats{}) {
		return nil, nil // no prior baseline for this device yet
	}
	if cur.readIOs > prev.readIOs && cur.readTicks >= prev.readTicks {
		readMs = new(float32(cur.readTicks-prev.readTicks) / float32(cur.readIOs-prev.readIOs))
	}
	if cur.writeIOs > prev.writeIOs && cur.writeTicks >= prev.writeTicks {
		writeMs = new(float32(cur.writeTicks-prev.writeTicks) / float32(cur.writeIOs-prev.writeIOs))
	}
	return readMs, writeMs
}

// wholeDiskRegex matches device names we want to keep: SCSI/SATA, virtio,
// Xen, IDE, NVMe (whole namespace), eMMC, device-mapper, software RAID
// arrays, and network block devices. Anything else (partitions, loop, ram,
// sr, etc.) is filtered out.
//
// Examples kept:    sda, sdb, vda, xvdb, hda, nvme0n1, mmcblk0, dm-0,
//
//	md0, md127, md_d0, md_home, nbd0
//
// Examples skipped: sda1, vda1, nvme0n1p1, mmcblk0p1, md_home1, loop0, ram0, sr0
//
// A named array ending in a digit (md_data1) is skipped too: its name cannot be
// told from the first partition of md_data.
var wholeDiskRegex = regexp.MustCompile(`^(sd[a-z]+|vd[a-z]+|xvd[a-z]+|hd[a-z]+|nvme\d+n\d+|mmcblk\d+|dm-\d+|md(_d)?\d+|md_\S*\D|nbd\d+)$`)

// isWholeDisk returns true if the device name matches a whole-disk pattern.
func isWholeDisk(device string) bool {
	return wholeDiskRegex.MatchString(device)
}
