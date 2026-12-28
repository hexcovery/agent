// Package systemd collects systemd unit states by invoking `systemctl`.
package systemd

import (
	"bufio"
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/collector/procout"
)

// listFunc returns the raw output of the systemctl unit listing. It is a field
// so tests can inject a fixture without a real systemd. The production
// implementation runs `systemctl list-units` with a fixed, non-interpolated
// argument list.
type listFunc func(ctx context.Context) ([]byte, error)

// Collector reports one row per systemd service unit per scrape.
type Collector struct {
	sink      collector.Sink
	hostIDBin []byte
	host      string
	list      listFunc

	// warned holds the notice back while the condition persists — a non-systemd
	// host would otherwise log every scrape — and is cleared by a successful
	// listing, so a D-Bus that breaks again is reported again.
	warned bool
}

// New creates a systemd collector that shells out to the real `systemctl`.
func New(sink collector.Sink, hostID uuid.UUID, hostname string) *Collector {
	return newWithList(sink, hostID, hostname, runSystemctl)
}

// newWithList builds a collector over an injected listFunc (test seam).
func newWithList(sink collector.Sink, hostID uuid.UUID, hostname string, list listFunc) *Collector {
	return &Collector{
		sink:      sink,
		hostIDBin: hostID[:],
		host:      hostname,
		list:      list,
	}
}

// Name returns the collector name.
func (c *Collector) Name() string { return "systemd" }

// runSystemctl invokes `systemctl list-units` with a fixed argument list.
// SECURITY: arguments are constant literals — no user input is interpolated.
func runSystemctl(ctx context.Context) ([]byte, error) {
	return procout.Output(ctx, "systemctl",
		"list-units", "--type=service", "--all",
		"--no-legend", "--no-pager", "--plain")
}

// Collect lists systemd service units and emits their states. On a host
// without systemd (or any systemctl error) it warns and returns nil — a
// missing systemd is not a collection failure.
func (c *Collector) Collect(ctx context.Context) error {
	out, err := c.list(ctx)
	if err != nil {
		// A systemctl killed by the collection deadline is a stalled D-Bus,
		// not a host without systemd. Reporting it as the latter is wrong, and
		// marking the condition here would silence the next real failure.
		if ctx.Err() != nil {
			slog.Warn("systemctl did not finish within the collection interval, skipping this cycle",
				"err", ctx.Err())
			return nil
		}
		if !c.warned {
			// `reason` is systemctl's own words — "Failed to connect to bus"
			// reads very differently from "exit status 1", and it is the only
			// thing that tells a host without systemd apart from a broken one.
			slog.Warn("systemctl is not answering, unit states will not be reported",
				"err", err, "reason", procout.Reason(err))
			c.warned = true
		}
		return nil
	}
	c.warned = false

	now := time.Now().UnixNano()
	units := parseUnits(out)
	if len(units) == 0 {
		return nil
	}

	metrics := make([]*ingestpb.SystemdUnitMetric, 0, len(units))
	for i := range units {
		u := units[i]
		metrics = append(metrics, &ingestpb.SystemdUnitMetric{
			HostId:            c.hostIDBin,
			TimestampUnixNano: now,
			Host:              c.host,
			Unit:              u.name,
			LoadState:         u.load,
			ActiveState:       u.active,
			SubState:          u.sub,
		})
	}

	c.sink.Send(&collector.Message{SystemdUnits: metrics})
	return nil
}

// unit is one parsed systemctl row.
type unit struct {
	name   string
	load   string
	active string
	sub    string
}

// parseUnits parses `systemctl list-units --no-legend --plain` output. Each
// row is "UNIT LOAD ACTIVE SUB DESCRIPTION..."; the description (everything
// past the 4th column) is discarded. Rows with fewer than 4 columns are
// skipped.
func parseUnits(out []byte) []unit {
	var units []unit
	sc := bufio.NewScanner(strings.NewReader(string(out)))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 4 {
			continue
		}
		units = append(units, unit{
			name:   fields[0],
			load:   fields[1],
			active: fields[2],
			sub:    fields[3],
		})
	}
	return units
}
