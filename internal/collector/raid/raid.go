// Package raid collects software-RAID (mdadm) array state from /proc/mdstat.
// /proc/mdstat is world-readable, so this collector needs no privileges. Off by
// default; enabled on bare-metal hosts that run mdadm arrays.
package raid

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/safeconv"
)

// Collector reads mdadm array state from /proc/mdstat.
type Collector struct {
	sink       collector.Sink
	hostIDBin  []byte
	host       string
	mdstatPath string // injectable for tests; default /proc/mdstat

	unreadableWarned bool
}

// New creates a RAID collector reading the live /proc/mdstat.
func New(sink collector.Sink, hostID uuid.UUID, hostname string) *Collector {
	return newWithPath(sink, hostID, hostname, "/proc/mdstat")
}

func newWithPath(sink collector.Sink, hostID uuid.UUID, hostname, path string) *Collector {
	return &Collector{sink: sink, hostIDBin: hostID[:], host: hostname, mdstatPath: path}
}

func (c *Collector) Name() string { return "raid" }

// Collect parses /proc/mdstat and emits one RaidArrayMetric per array. A host with no
// software RAID (no /proc/mdstat, or no arrays) produces no metrics — not an error.
func (c *Collector) Collect(ctx context.Context) error {
	data, err := os.ReadFile(c.mdstatPath)
	if err != nil {
		// Absence is the normal case and stays silent. Anything else is a host
		// that has RAID state we cannot read, which otherwise looks exactly
		// like a host that has none — and this collector would go quiet for
		// good with nothing said. Reset on success, so a condition that comes
		// and goes is reported each time it returns.
		if !errors.Is(err, fs.ErrNotExist) && !c.unreadableWarned {
			slog.Warn("raid: cannot read mdstat, array health will not be reported",
				"path", c.mdstatPath, "err", err)
			c.unreadableWarned = true
		}
		return nil
	}
	c.unreadableWarned = false
	arrays := parseMdstat(string(data), time.Now().UnixNano(), c.hostIDBin, c.host)
	if len(arrays) == 0 {
		return nil
	}
	c.sink.Send(&collector.Message{Raid: arrays})
	return nil
}

var (
	// Name, state, level (an inactive array has none) and the rest of the line.
	arrayHeaderRe = regexp.MustCompile(`^(md\S*) : (?:(inactive)|(\S+)(?: \((?:auto-)?read-only\))? (\S+))(.*)$`)
	countsRe      = regexp.MustCompile(`\[(\d+)/(\d+)\]`)
	upDownRe      = regexp.MustCompile(`\[([U_]+)\]`)
	// The kernel writes a word in place of the percentage for a sync that waits its
	// turn (DELAYED), waits for a first write (PENDING) or runs on another node (REMOTE).
	syncRe = regexp.MustCompile(`(resync|recover|reshape|check)y?\s*=\s*(?:([\d.]+)%|DELAYED|PENDING|REMOTE)`)
)

// parseMdstat parses the /proc/mdstat text into one RaidArrayMetric per md device.
// Each array's header line names it (level, member devices); the following line
// carries the [total/active] counts + the [UU_] up/down map; an optional third
// line carries a resync/recovery that runs or waits.
func parseMdstat(content string, now int64, hostIDBin []byte, host string) []*ingestpb.RaidArrayMetric {
	lines := strings.Split(content, "\n")
	var arrays []*ingestpb.RaidArrayMetric

	for i := 0; i < len(lines); i++ {
		m := arrayHeaderRe.FindStringSubmatch(strings.TrimSpace(lines[i]))
		if m == nil {
			continue
		}
		arr := &ingestpb.RaidArrayMetric{
			HostId:            hostIDBin,
			TimestampUnixNano: now,
			Host:              host,
			Array:             m[1],
			State:             m[2] + m[3],
			Level:             m[4],
			SyncAction:        "idle",
			// "broken": more members are gone than the level tolerates, and one
			// without redundancy (raid0) has no counts to tell it from.
			Degraded: m[3] == "broken",
		}
		countFailedSpare(m[5], arr)

		// Look ahead a few lines for the counts/status + sync progress lines,
		// stopping at the next array header or a blank separator.
		for j := i + 1; j < len(lines) && j <= i+3; j++ {
			line := lines[j]
			if arrayHeaderRe.MatchString(strings.TrimSpace(line)) || strings.TrimSpace(line) == "" {
				break
			}
			applyCounts(line, arr)
			applySync(line, arr)
		}
		if arr.Degraded {
			arr.State = "degraded"
		}
		arrays = append(arrays, arr)
	}
	return arrays
}

// countFailedSpare counts (F)ailed and (S)pare member markers in the header's
// device list (e.g. "sdd1[3](F) sde1[4](S)").
func countFailedSpare(devices string, arr *ingestpb.RaidArrayMetric) {
	arr.DevicesFailed = safeconv.U32(strings.Count(devices, "(F)"))
	arr.DevicesSpare = safeconv.U32(strings.Count(devices, "(S)"))
}

// applyCounts reads "[total/active]" + the "[UU_]" map into the array. Degraded
// when active < total or any member is down ("_").
func applyCounts(line string, arr *ingestpb.RaidArrayMetric) {
	if c := countsRe.FindStringSubmatch(line); c != nil {
		total, _ := strconv.ParseUint(c[1], 10, 32)
		active, _ := strconv.ParseUint(c[2], 10, 32)
		arr.DevicesTotal = uint32(total)
		arr.DevicesActive = uint32(active)
		if active < total {
			arr.Degraded = true
		}
	}
	if u := upDownRe.FindStringSubmatch(line); len(u) > 1 && strings.Contains(u[1], "_") {
		arr.Degraded = true
	}
}

// applySync reads a "recovery = 34.5%" line, or a "resync=DELAYED" one, which
// has no percentage.
func applySync(line string, arr *ingestpb.RaidArrayMetric) {
	s := syncRe.FindStringSubmatch(line)
	if s == nil {
		return
	}
	arr.SyncAction = s[1]
	if pct, err := strconv.ParseFloat(s[2], 32); err == nil {
		arr.SyncCompletedPct = new(float32(pct))
	}
}
