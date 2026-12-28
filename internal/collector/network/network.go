package network

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	"github.com/prometheus/procfs"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/hostroot"
)

// virtualInterfacePrefixes are interface name prefixes for non-physical
// interfaces that we don't want metrics for: bridges, container interfaces,
// CNI plugins, tunnels.
var virtualInterfacePrefixes = []string{
	"docker",  // Docker bridges
	"veth",    // virtual ethernet pairs (containers)
	"br-",     // user-defined Docker bridges
	"cni",     // generic CNI plugin
	"cilium",  // Cilium / eBPF networking
	"lxc",     // Cilium's per-pod veth ends (lxc<id>, lxc_health)
	"flannel", // Flannel overlay
	"weave",   // Weave Net
	"cali",    // Calico cali* interfaces
	"vxlan",   // VXLAN tunnels
	"kube-",   // kube-bridge etc.
	"tunl",    // IPIP tunnels (tunl0, tunl1, ...)
	"gre",     // GRE tunnels (gre0, gretap0, ...)
	"ipip",    // IPIP variants
	"tap",     // TAP devices (often used by VPNs/userspace)
	"sit",     // IPv6-in-IPv4 tunnels
	"ip6tnl",  // IPv6 tunnels
	"erspan",  // ERSPAN mirroring
}

// loopbackRegex matches the loopback interface and its numeric aliases on
// any OS (e.g. "lo", "lo0", "lo1"). Using prefix matching for "lo" would
// incorrectly drop interfaces that just happen to start with "lo".
var loopbackRegex = regexp.MustCompile(`^lo\d*$`)

// isVirtualInterface returns true for non-physical interfaces we want to skip.
func isVirtualInterface(name string) bool {
	if loopbackRegex.MatchString(name) {
		return true
	}
	for _, p := range virtualInterfacePrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// Collector collects network interface metrics.
type Collector struct {
	sink      collector.Sink
	hostIDBin []byte
	host      string
	fs        procfs.FS

	// sysClassNet is the sysfs root for per-interface link state
	// (operstate, speed). Defaults to "/sys/class/net"; tests point it at a
	// fixture tree.
	sysClassNet string
}

// New creates a new network metrics collector reading the live /proc under
// hostRoot ("" for the agent's own). Under a host root the interfaces are read
// through init's <root>/proc/1/net: the container's own /proc/net is the pod's
// network namespace, not the host's.
func New(sink collector.Sink, hostID uuid.UUID, host, hostRoot string) (*Collector, error) {
	procRoot := hostroot.Path("", "proc")
	if hostRoot != "" {
		procRoot = hostroot.Path(hostRoot, "proc", "1")
	}
	fs, err := procfs.NewFS(procRoot)
	if err != nil {
		return nil, fmt.Errorf("open procfs at %s: %w", procRoot, err)
	}
	c := newWithFS(sink, hostID, host, fs)
	c.sysClassNet = hostroot.Path(hostRoot, "sys", "class", "net")
	return c, nil
}

// newWithFS builds a collector over an arbitrary procfs root so tests can
// point at a fixture /proc tree (procfs.NewFS) and assert parsed values.
func newWithFS(sink collector.Sink, hostID uuid.UUID, host string, fs procfs.FS) *Collector {
	return &Collector{
		sink:        sink,
		hostIDBin:   hostID[:],
		host:        host,
		fs:          fs,
		sysClassNet: "/sys/class/net",
	}
}

// Name returns the collector name.
func (c *Collector) Name() string {
	return "network"
}

// Collect gathers network metrics and sends them to the sink.
func (c *Collector) Collect(ctx context.Context) error {
	netDev, err := c.fs.NetDev()
	if err != nil {
		return fmt.Errorf("read /proc/net/dev: %w", err)
	}

	now := time.Now()
	hostID := c.hostIDBin

	metrics := make([]*ingestpb.NetworkMetric, 0, len(netDev))

	for iface := range netDev {
		stats := netDev[iface]
		// Filter: skip virtual / non-host network devices that pollute metrics.
		if isVirtualInterface(iface) {
			continue
		}

		operstate, speedBytes := c.linkState(iface)

		metrics = append(metrics, &ingestpb.NetworkMetric{
			HostId:            hostID,
			TimestampUnixNano: now.UnixNano(),
			Host:              c.host,
			Interface:         iface,

			// Link state, best-effort
			Operstate:           operstate,
			SpeedBytesPerSecond: speedBytes,

			// Receive
			RxBytes:      stats.RxBytes,
			RxPackets:    stats.RxPackets,
			RxErrors:     stats.RxErrors,
			RxDropped:    stats.RxDropped,
			RxFifo:       stats.RxFIFO,
			RxFrame:      stats.RxFrame,
			RxCompressed: stats.RxCompressed,
			RxMulticast:  stats.RxMulticast,

			// Transmit
			TxBytes:      stats.TxBytes,
			TxPackets:    stats.TxPackets,
			TxErrors:     stats.TxErrors,
			TxDropped:    stats.TxDropped,
			TxFifo:       stats.TxFIFO,
			TxCollisions: stats.TxCollisions,
			TxCarrier:    stats.TxCarrier,
			TxCompressed: stats.TxCompressed,
		})
	}

	if len(metrics) > 0 {
		c.sink.Send(&collector.Message{
			Networks: metrics,
		})
	}

	return nil
}

// linkState reads /sys/class/net/<iface>/{operstate,speed}. Both files are
// best-effort: operstate may be absent ("" returned), and speed is absent or
// "-1" for virtual interfaces (nil returned). The speed file is in Mbit/s; we
// convert to bytes/s (×125000) to match the proto's speed_bytes_per_second field.
func (c *Collector) linkState(iface string) (operstate string, speedBytes *uint64) {
	base := filepath.Join(c.sysClassNet, iface)

	//#nosec G304 -- sysClassNet operator-controlled, iface from /proc/net/dev
	if data, err := os.ReadFile(filepath.Clean(filepath.Join(base, "operstate"))); err == nil {
		operstate = strings.TrimSpace(string(data))
	}

	//#nosec G304 -- sysClassNet operator-controlled, iface from /proc/net/dev
	if data, err := os.ReadFile(filepath.Clean(filepath.Join(base, "speed"))); err == nil {
		// Negative (-1) or unparseable means "unknown".
		if mbit, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); err == nil && mbit > 0 {
			speedBytes = new(uint64(mbit) * 125000)
		}
	}
	return operstate, speedBytes
}
