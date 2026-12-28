// Package identity owns the stable identifiers the agent reports to the
// server: the host UUID (Linux deployments) and the cluster UUID (Kubernetes
// deployments). Both are designed to survive process restarts and binary
// upgrades — a fresh UUID per restart would cause duplicate "hosts" or
// "clusters" to appear on the server every time the agent bounces.
package identity

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// hostIDFile is the filename inside the agent's StateDirectory where the
// host UUID is persisted.
const hostIDFile = "host-id"

// hostNamespace is the UUIDv5 namespace used to derive a host UUID from a
// machine-id. Stable forever — changing it would re-identify every existing
// host as new.
var hostNamespace = uuid.NewSHA1(uuid.NameSpaceOID, []byte("hexcovery-agent.host"))

// NodeID is the agent's host identity in Kubernetes mode: a deterministic UUIDv5
// of the cluster (see ClusterID) and the node name (from the downward-API `NODE_NAME`
// env). A node name is unique only within its cluster, hence both. Stable across
// restarts with NO persistence and NO machine-id — so the per-node "host" doesn't
// churn the way the random-UUID HostID fallback does inside a container. A recycled
// node with the same name keeps its id; a differently-named node is genuinely a new host.
func NodeID(clusterID uuid.UUID, nodeName string) uuid.UUID {
	return uuid.NewSHA1(hostNamespace, []byte("node:"+clusterID.String()+"/"+nodeName))
}

// HostID returns the agent's host identity. Resolution order:
//
//  1. <stateDir>/host-id — the persistent cache; honored above all else once
//     present. Lets the operator pin or carry an identity by writing the file.
//  2. /etc/machine-id → UUIDv5(hostNamespace, machine-id). Systemd convention,
//     world-readable, set once per OS install.
//  3. /var/lib/dbus/machine-id → same derivation. Older/pre-systemd D-Bus
//     systems write to this path; many distros symlink it to /etc/machine-id.
//  4. uuid.New() — last resort, random. Logged loudly.
//
// In cases 2-4 the resulting UUID is also (best-effort) written to
// <stateDir>/host-id, so subsequent restarts always hit case 1. machine-id is
// only a seed for the first run, never a recurring read.
func HostID(stateDir string) uuid.UUID {
	path := filepath.Join(stateDir, hostIDFile)

	if id, ok := readPersistedID(path); ok {
		return id
	}
	if id, ok := derivedFromMachineID("/etc/machine-id"); ok {
		persistID(path, id)
		return id
	}
	if id, ok := derivedFromMachineID("/var/lib/dbus/machine-id"); ok {
		persistID(path, id)
		return id
	}
	id := uuid.New()
	slog.Warn("no machine-id available and no persisted host id; generated a random host id", "host_id", id)
	persistID(path, id)
	return id
}

func readPersistedID(path string) (uuid.UUID, bool) {
	raw, err := os.ReadFile(path) // #nosec G304 -- path is from the agent's StateDirectory, not user input
	if err != nil {
		return uuid.Nil, false
	}
	id, err := uuid.Parse(strings.TrimSpace(string(raw)))
	if err != nil {
		slog.Warn("persisted host id is malformed; falling through to machine-id", "path", path, "err", err)
		return uuid.Nil, false
	}
	return id, true
}

func derivedFromMachineID(path string) (uuid.UUID, bool) {
	raw, err := os.ReadFile(path) // #nosec G304 -- known well-known machine-id paths, not user input
	if err != nil {
		return uuid.Nil, false
	}
	mid := strings.TrimSpace(string(raw))
	if len(mid) != 32 {
		return uuid.Nil, false
	}
	return uuid.NewSHA1(hostNamespace, []byte(mid)), true
}

func persistID(path string, id uuid.UUID) {
	// Best-effort: the agent runs with the id it has.
	if err := os.WriteFile(path, []byte(id.String()+"\n"), 0o600); err != nil {
		slog.Warn("could not persist the host id: without a machine-id this host is a new one after every restart; "+
			"make the directory writable by the agent", "path", path, "err", err)
	}
}

// ClusterID returns the cluster identity for a Kubernetes deployment.
//
// Uses the UID of the kube-system namespace, which is set when the cluster is
// initialized and immutable for its life — the de-facto cluster identifier
// used by upstream tools (Istio, Datadog, Prometheus operator, …).
//
// No fallback: a node reported under any other id would be a second host, so the
// caller should treat this error as fatal and let the pod be restarted.
func ClusterID(ctx context.Context, client kubernetes.Interface) (uuid.UUID, error) {
	ns, err := client.CoreV1().Namespaces().Get(ctx, "kube-system", metav1.GetOptions{})
	if err != nil {
		return uuid.Nil, fmt.Errorf("get kube-system namespace: %w", err)
	}
	id, err := uuid.Parse(string(ns.UID))
	if err != nil {
		return uuid.Nil, fmt.Errorf("parse kube-system namespace UID %q: %w", ns.UID, err)
	}
	return id, nil
}
