package network

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/uuid"
	"github.com/prometheus/procfs"

	ingestpb "github.com/hexcovery/api/ingest/v1"

	"github.com/hexcovery/agent/internal/collector/collectortest"
)

// TestCollector_Fixtures parses a fixture /proc/net/dev and asserts the exact
// emitted NetworkMetrics cross-platform: virtual interfaces (lo) are dropped,
// eth0's rx/tx counters are parsed correctly.
func TestCollector_Fixtures(t *testing.T) {
	fs, err := procfs.NewFS("testdata/proc")
	if err != nil {
		t.Fatalf("open fixture procfs: %v", err)
	}
	sink := &collectortest.Sink{}
	col := newWithFS(sink, uuid.New(), "fixture-host", fs)
	col.sysClassNet = "testdata/sys_class_net"

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	msgs := sink.Messages()
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}

	byIface := map[string]*ingestpb.NetworkMetric{}
	for _, n := range msgs[0].Networks {
		byIface[n.Interface] = n
	}
	if _, ok := byIface["lo"]; ok {
		t.Error("loopback should be filtered out")
	}
	eth0 := byIface["eth0"]
	if eth0 == nil {
		t.Fatal("eth0 missing")
	}

	// Link state from the sysfs fixture: operstate=up, speed=1000 Mbit/s.
	if eth0.Operstate != "up" {
		t.Errorf("eth0.Operstate = %q, want up", eth0.Operstate)
	}
	if eth0.GetSpeedBytesPerSecond() != 1000*125000 {
		t.Errorf("eth0.SpeedBytesPerSecond = %d, want %d (1000 Mbit/s ×125000)", eth0.GetSpeedBytesPerSecond(), 1000*125000)
	}

	for _, c := range []struct {
		name string
		got  uint64
		want uint64
	}{
		{"RxBytes", eth0.RxBytes, 1000000},
		{"RxPackets", eth0.RxPackets, 5000},
		{"RxErrors", eth0.RxErrors, 1},
		{"RxDropped", eth0.RxDropped, 2},
		{"TxBytes", eth0.TxBytes, 2000000},
		{"TxPackets", eth0.TxPackets, 6000},
		{"TxErrors", eth0.TxErrors, 3},
		{"TxDropped", eth0.TxDropped, 4},
	} {
		if c.got != c.want {
			t.Errorf("eth0.%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

// TestLinkState covers the sysfs link-state reads directly: a real iface
// (up, 1000 Mbit/s), a down iface whose speed is -1 (virtual → none), and an
// absent iface (neither field, no error).
func TestLinkState(t *testing.T) {
	col := &Collector{sysClassNet: "testdata/sys_class_net"}

	if op, sp := col.linkState("eth0"); op != "up" || sp == nil || *sp != 1000*125000 {
		t.Errorf("eth0 = %q/%v, want up/%d", op, sp, 1000*125000)
	}
	// eth1: operstate=down, speed=-1.
	if op, sp := col.linkState("eth1"); op != "down" || sp != nil {
		t.Errorf("eth1 = %q/%d, want down and no speed", op, *sp)
	}
	// Absent interface: empty operstate, no speed, no panic.
	if op, sp := col.linkState("does-not-exist"); op != "" || sp != nil {
		t.Errorf("missing iface = %q/%v, want neither", op, sp)
	}
}

// Under a host root the interfaces come from init's network namespace,
// <root>/proc/1/net/dev, and their link state from <root>/sys/class/net.
func TestNew_HostRoot(t *testing.T) {
	root := t.TempDir()
	netDir := filepath.Join(root, "proc", "1", "net")
	if err := os.MkdirAll(netDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dev, err := os.ReadFile("testdata/proc/net/dev")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(netDir, "dev"), dev, 0o600); err != nil {
		t.Fatal(err)
	}
	classNet, err := filepath.Abs("testdata/sys_class_net")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.MkdirAll(filepath.Join(root, "sys", "class"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink(classNet, filepath.Join(root, "sys", "class", "net")); err != nil {
		t.Fatal(err)
	}

	sink := &collectortest.Sink{}
	col, err := New(sink, uuid.New(), "node-a", root)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	ops := map[string]string{}
	for _, m := range sink.Messages()[0].Networks {
		ops[m.Interface] = m.Operstate
	}
	if len(ops) != 1 || ops["eth0"] != "up" {
		t.Errorf("interfaces/operstate = %v, want eth0 up, read from the host root", ops)
	}
}

func TestIsVirtualInterface(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		// Loopback variants — should be filtered.
		{"lo", true},
		{"lo0", true},
		{"lo1", true},

		// Real interface names that *start* with "lo" — must NOT be filtered.
		{"local0", false},
		{"loopback-bridge", false}, // not a standard name but exercises the prefix trap
		{"longeth0", false},

		// Virtual / container interfaces — filtered.
		{"docker0", true},
		{"veth1234", true},
		{"br-abcd", true},
		{"cni0", true},
		{"cilium_host", true},
		{"lxc0123456789ab", true}, // Cilium's per-pod veth on a node
		{"lxc_health", true},
		{"flannel.1", true},
		{"weave", true},
		{"cali12345", true},
		{"vxlan0", true},
		{"kube-bridge", true},

		// Tunnel interfaces — filtered.
		{"tunl0", true},
		{"gre0", true},
		{"gretap0", true},
		{"ipip0", true},
		{"tap0", true},
		{"sit0", true},
		{"ip6tnl0", true},
		{"erspan0", true},

		// Real interfaces — must NOT be filtered.
		{"eth0", false},
		{"ens192", false},
		{"wlan0", false},
		{"enp0s3", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isVirtualInterface(tt.name); got != tt.want {
				t.Errorf("isVirtualInterface(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestCollector(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Skipping test on non-Linux OS")
	}

	sink := &collectortest.Sink{}
	hostID := uuid.New()

	col, err := New(sink, hostID, "test-host", "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}

	msgs := sink.Messages()
	if len(msgs) != 1 {
		t.Fatalf("len(messages) = %d, want 1", len(msgs))
	}

	// Whatever this machine has, loopback is never reported and every row is
	// stamped. The exact values are asserted against fixtures in
	// TestCollector_Fixtures; a host with only loopback legitimately reports
	// nothing here, which is why this asserts over the rows rather than
	// reaching for the first one.
	for _, net := range msgs[0].Networks {
		if net.Host != "test-host" {
			t.Errorf("Host = %s, want test-host", net.Host)
		}
		if net.Interface == "" {
			t.Error("an interface was reported with no name")
		}
		if net.Interface == "lo" {
			t.Error("loopback was reported; it should be filtered out")
		}
		if net.TimestampUnixNano == 0 {
			t.Errorf("%s has no timestamp", net.Interface)
		}
	}
}

func TestCollectorName(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Skipping test on non-Linux OS")
	}

	sink := &collectortest.Sink{}
	col, err := New(sink, uuid.New(), "test-host", "")
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if col.Name() != "network" {
		t.Errorf("Name() = %s, want network", col.Name())
	}
}
