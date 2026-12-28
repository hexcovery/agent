package main

import (
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"time"

	"github.com/hexcovery/agent/internal/collector/k8s"
	"github.com/hexcovery/agent/internal/exporter"
	"github.com/hexcovery/agent/internal/health"
)

// maxSilence is far beyond what a turn of a loop takes: an export round is cut
// off after ten seconds.
const maxSilence = 2 * time.Minute

// clusterMaxSilence allows for the wait between two collections and for one
// collection, each at most an interval.
func clusterMaxSilence(interval time.Duration) time.Duration {
	return maxSilence + 2*interval
}

func exportLoop(exp *exporter.Exporter) health.Loop {
	return health.Loop{Name: "export", LastTurn: exp.LastTurn, MaxSilence: maxSilence}
}

// serveNodeHealth answers the probes of a node's pod: ready once the server has
// taken its data, so that a rollout stops at the first node a new version fails on.
func serveNodeHealth(exp *exporter.Exporter, collectors int) stopFunc {
	return serveHealth(&health.Checks{
		Loops:    []health.Loop{exportLoop(exp)},
		Ready:    nodeReady(collectors, exp.Accepted()),
		NotReady: "the server has not accepted any data yet: the pod's log says why",
	})
}

// nodeReady is accepted, or already closed when no periodic collector will send
// anything: logs alone may stay silent for hours.
func nodeReady(collectors int, accepted <-chan struct{}) <-chan struct{} {
	if collectors > 0 {
		return accepted
	}
	now := make(chan struct{})
	close(now)
	return now
}

// serveClusterHealth answers the probes of the cluster agent: ready once it knows
// who leads, itself or not. Waiting for an export would deadlock a rollout: the
// new pod sends nothing until the old one, which leads, is stopped, and that
// waits for the new one to be ready.
func serveClusterHealth(exp *exporter.Exporter, ca *k8s.ClusterAgent, interval time.Duration) stopFunc {
	return serveHealth(&health.Checks{
		Loops: []health.Loop{
			exportLoop(exp),
			{Name: "cluster collection", LastTurn: ca.LastTurn, MaxSilence: clusterMaxSilence(interval)},
		},
		Ready:    ca.Elected(),
		NotReady: "no leader elected yet: the cluster agent needs its Lease, the pod's log says why",
	})
}

// serveHealth does nothing where no port is set, as on a plain host.
func serveHealth(checks *health.Checks) stopFunc {
	port, err := healthPort()
	if err != nil {
		fatal("cannot answer the health probes", err)
	}
	if port == 0 {
		return func() {}
	}
	_, stop, err := checks.Serve(port)
	if err != nil {
		fatal("cannot answer the health probes", err)
	}
	slog.Info("answering the health probes", "port", port)
	return stop
}

// healthPort is the port the chart sets, 0 when it set none.
func healthPort() (int, error) {
	value := os.Getenv("HEALTH_PORT")
	if value == "" {
		return 0, nil
	}
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("HEALTH_PORT is %q, want a port number from 1 to 65535 (the chart's healthPort)", value)
	}
	return port, nil
}
