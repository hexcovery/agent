package systemd

import (
	"os"
	"strings"
	"testing"
)

// TestServiceUnitGrantsJournalAccess pins three invariants of the
// hexcovery-agent.service unit that together make the agent able to
// collect logs:
//
//  1. User=hexcovery-agent — runs as a dedicated non-root user. Don't
//     "fix" log collection by escalating to root; the right fix is
//     additional groups, not more privilege.
//  2. SupplementaryGroups contains systemd-journal — without it the
//     JournaldTailer's `journalctl --follow --unit=...` subprocess
//     returns an empty stream and silently collects nothing.
//  3. SupplementaryGroups contains adm — needed for /var/log/* files
//     on Debian/Ubuntu when rsyslog is installed. Harmless when it
//     isn't.
//
// If any of these regress (e.g. someone drops SupplementaryGroups
// while reformatting, or switches to User=root), this test fails
// before the change reaches a customer.
func TestServiceUnitGrantsJournalAccess(t *testing.T) {
	data, err := os.ReadFile("hexcovery-agent.service")
	if err != nil {
		t.Fatalf("read service file: %v", err)
	}
	unit := string(data)

	mustContainLine(t, unit, "User=hexcovery-agent")
	mustContainLine(t, unit, "Group=hexcovery-agent")

	suppLine := findLine(unit, "SupplementaryGroups=")
	if suppLine == "" {
		t.Fatalf("service file missing SupplementaryGroups= directive\n--- file ---\n%s", unit)
	}
	if !strings.Contains(suppLine, "systemd-journal") {
		t.Fatalf("SupplementaryGroups missing systemd-journal — journald log collection will silently produce no data\nline: %q", suppLine)
	}
	if !strings.Contains(suppLine, "adm") {
		t.Fatalf("SupplementaryGroups missing adm — /var/log/* file tailing will fail on systems with rsyslog\nline: %q", suppLine)
	}
}

// TestServiceUnitGrantsProcessVisibility pins the capability grant that makes the
// process collector report complete per-process I/O. CAP_DAC_READ_SEARCH must be
// in AmbientCapabilities (granted); CAP_SYS_PTRACE must NOT be ambient (it stays a
// ceiling-only opt-in — the more invasive cap). Dropping the ambient grant silently
// degrades per-process I/O back to zero with no other signal.
func TestServiceUnitGrantsProcessVisibility(t *testing.T) {
	data, err := os.ReadFile("hexcovery-agent.service")
	if err != nil {
		t.Fatalf("read service file: %v", err)
	}
	unit := string(data)

	ambient := findLine(unit, "AmbientCapabilities=")
	if ambient == "" {
		t.Fatalf("service file missing AmbientCapabilities= — per-process I/O will read zero\n--- file ---\n%s", unit)
	}
	if !strings.Contains(ambient, "CAP_DAC_READ_SEARCH") {
		t.Fatalf("AmbientCapabilities missing CAP_DAC_READ_SEARCH — full per-process I/O won't be collected\nline: %q", ambient)
	}
	if strings.Contains(ambient, "CAP_SYS_PTRACE") {
		t.Fatalf("CAP_SYS_PTRACE must stay ceiling-only, not granted via AmbientCapabilities\nline: %q", ambient)
	}
}

// Units stop in the reverse of their start order, so these keep the network
// and D-Bus up while the agent stops: it asks systemd whether a reboot or a
// poweroff is queued and tells the server. Verified on a real reboot: without
// dbus.service here, D-Bus was gone before the agent had finished.
func TestServiceUnitStopsBeforeNetworkAndDBus(t *testing.T) {
	unit := readUnit(t, "hexcovery-agent.service")
	after := strings.Fields(strings.TrimPrefix(findLine(unit, "After="), "After="))
	for _, want := range []string{"network-online.target", "dbus.service"} {
		found := false
		for _, a := range after {
			found = found || a == want
		}
		if !found {
			t.Errorf("After= lacks %s — the shutdown event would be sent without it\nAfter=%v", want, after)
		}
	}
}

// The daemon is a read-only consumer of /proc, /sys and /var/log with one TCP
// destination: every sandbox directive below costs nothing for that workload
// and each one closes a class of escalation.
func TestServiceUnitIsSandboxed(t *testing.T) {
	unit := readUnit(t, "hexcovery-agent.service")
	for _, directive := range []string{
		"NoNewPrivileges=true", "PrivateTmp=true", "PrivateDevices=true",
		"ProtectSystem=strict", "ProtectHome=true",
		"ProtectKernelTunables=true", "ProtectKernelModules=true", "ProtectKernelLogs=true",
		"ProtectControlGroups=true", "ProtectClock=true",
		"RestrictNamespaces=true", "RestrictRealtime=true", "RestrictSUIDSGID=true",
		"LockPersonality=true", "MemoryDenyWriteExecute=true",
		"RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX AF_NETLINK",
		"SystemCallFilter=@system-service", "SystemCallArchitectures=native",
		"UMask=0077",
	} {
		mustContainLine(t, unit, directive)
	}
}

// Device capabilities are root-equivalent: an agent that nobody opted into
// disk health must not be able to acquire them at all. This is the default
// posture, and the drop-in below is the only thing that changes it.
func TestServiceUnitHasNoDeviceCapabilities(t *testing.T) {
	unit := readUnit(t, "hexcovery-agent.service")
	bounding := findLine(unit, "CapabilityBoundingSet=")
	for _, capability := range []string{"CAP_SYS_RAWIO", "CAP_SYS_ADMIN"} {
		if strings.Contains(bounding, capability) {
			t.Errorf("daemon bounding set includes %s; it belongs to the opt-in SMART drop-in\nline: %q", capability, bounding)
		}
	}
}

// The drop-in an operator installs to turn SMART on. systemd merges
// list-valued settings across drop-ins, so it adds the two device capabilities
// to the base unit's CAP_DAC_READ_SEARCH rather than replacing it — repeating
// that one here would be harmless today and a trap the first time someone
// reaches for a `~` prefix.
func TestSmartDropInGrantsOnlyWhatSmartctlNeeds(t *testing.T) {
	unit := readUnit(t, "hexcovery-agent-smart.conf")

	for _, directive := range []string{
		"CapabilityBoundingSet=CAP_SYS_RAWIO CAP_SYS_ADMIN",
		"AmbientCapabilities=CAP_SYS_RAWIO CAP_SYS_ADMIN",
		"PrivateDevices=false",
		"DevicePolicy=closed",
	} {
		mustContainLine(t, unit, directive)
	}

	// PrivateDevices=true implies DevicePolicy=closed and strips CAP_SYS_RAWIO
	// from the bounding set; turning it off drops both, which is why the device
	// cgroup has to be re-stated rather than inherited.
	if strings.Contains(findLine(unit, "AmbientCapabilities="), "CAP_DAC_READ_SEARCH") {
		t.Error("CAP_DAC_READ_SEARCH comes from the base unit; the drop-in must not repeat it")
	}

	// smartctl opens ATA, SCSI and NVMe nodes O_RDONLY|O_NONBLOCK, and the
	// device cgroup checks the open mode. A `w` here would hand raw sector
	// writes to the daemon for nothing.
	allows := 0
	for _, line := range strings.Split(unit, "\n") {
		trimmed := strings.TrimSpace(line)
		rule, ok := strings.CutPrefix(trimmed, "DeviceAllow=")
		if !ok {
			continue
		}
		allows++
		if !strings.HasSuffix(rule, " r") {
			t.Errorf("DeviceAllow must be read-only, got %q", trimmed)
		}
	}
	if allows == 0 {
		t.Error("DevicePolicy=closed with no DeviceAllow denies every disk")
	}

	// A drop-in that re-states SystemCallFilter= replaces nothing and adds
	// nothing: the base unit's @system-service already contains ioctl.
	if line := findLine(unit, "SystemCallFilter="); line != "" {
		t.Errorf("the base unit's system call filter already allows smartctl, got %q", line)
	}
}

func readUnit(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(data)
}

func mustContainLine(t *testing.T, haystack, needle string) {
	t.Helper()
	if findLine(haystack, needle) == "" {
		t.Fatalf("service file missing line containing %q", needle)
	}
}

func findLine(haystack, prefix string) string {
	for _, line := range strings.Split(haystack, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, prefix) {
			return trimmed
		}
	}
	return ""
}
