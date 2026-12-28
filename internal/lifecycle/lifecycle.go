// Package lifecycle tells the server when the host is going away on purpose: a
// reboot or poweroff systemd has queued as it stops the agent. A plain stop of
// the agent queues neither, and reports nothing.
package lifecycle

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"

	"github.com/hexcovery/agent/internal/collector/procout"
)

const (
	Reboot   = "reboot"
	Poweroff = "poweroff"
)

// targets maps systemd's shutdown targets to the event the server knows.
var targets = map[string]string{
	"reboot.target":      Reboot,
	"kexec.target":       Reboot,
	"soft-reboot.target": Reboot,
	"poweroff.target":    Poweroff,
	"halt.target":        Poweroff,
}

// jobsFunc returns the raw output of `systemctl list-jobs` (test seam).
type jobsFunc func(ctx context.Context) ([]byte, error)

// listJobs asks systemd for its queued jobs. It needs D-Bus, which stops during
// shutdown too: call it first thing on SIGTERM (the unit orders the agent after
// dbus.service so it is still there).
// SECURITY: arguments are constant literals — no user input is interpolated.
func listJobs(ctx context.Context) ([]byte, error) {
	return procout.Output(ctx, "systemctl", "list-jobs", "--no-legend", "--no-pager", "--plain")
}

// Sender delivers one event to the server.
type Sender func(context.Context, *ingestpb.LifecycleEvent) error

// Report sends the shutdown systemd has queued, if any, and returns which one
// it was ("" when none) with the send's error.
func Report(ctx context.Context, send Sender, hostID uuid.UUID, host string) (string, error) {
	return report(ctx, listJobs, send, hostID, host, time.Now())
}

func report(ctx context.Context, jobs jobsFunc, send Sender, hostID uuid.UUID, host string, at time.Time) (string, error) {
	event, ok := detect(ctx, jobs)
	if !ok {
		return "", nil
	}
	return event, send(ctx, &ingestpb.LifecycleEvent{
		TimestampUnixNano: at.UnixNano(),
		Event:             event,
		Host:              host,
		HostId:            hostID[:],
	})
}

// detect reads the queued jobs for a shutdown target. No systemd, or a
// systemctl that fails, is no shutdown: the server then judges the silence as
// it always has.
func detect(ctx context.Context, jobs jobsFunc) (string, bool) {
	out, err := jobs(ctx)
	if err != nil {
		return "", false
	}
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) < 2 {
			continue
		}
		if event, ok := targets[fields[1]]; ok {
			return event, true
		}
	}
	return "", false
}
