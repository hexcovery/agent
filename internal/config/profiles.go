package config

import (
	"fmt"
	"sort"
	"strings"
	"time"
)

// Profile defines collector defaults for a specific deployment scenario.
type Profile struct {
	Host       bool
	Disk       bool
	Filesystem bool
	Network    bool
	Process    bool
	Kubernetes bool
}

// cloudK8sProfile is the default for managed Kubernetes services (EKS, GKE,
// AKS): only K8s collectors, no host-level metrics since the underlying nodes
// are not directly accessible to the customer.
var cloudK8sProfile = Profile{Kubernetes: true}

var profiles = map[string]Profile{
	"linux": {
		Host:       true,
		Disk:       true,
		Filesystem: true,
		Network:    true,
		Process:    true,
	},
	"bare-metal": {
		Host:       true,
		Disk:       true,
		Filesystem: true,
		Network:    true,
		Process:    true,
		Kubernetes: true,
	},
	"eks": cloudK8sProfile,
	"gke": cloudK8sProfile,
	"aks": cloudK8sProfile,
}

// applyProfileDefaults applies profile-based defaults to collectors that don't have
// explicit configuration. Explicit config always overrides profile defaults.
func applyProfileDefaults(cfg *Config) error {
	if cfg.Profile == "" {
		return nil // no profile, nothing to apply
	}

	profile, ok := profiles[cfg.Profile]
	if !ok {
		return unknownProfileError(cfg.Profile)
	}

	// The profile fills in `enabled` only where the operator left it unwritten.
	// Everything else they configured — an interval, a process mode — says how
	// the collector runs, never whether it runs.

	setDefaultEnabled(&cfg.Collectors.Host.Enabled, profile.Host)
	setDefaultEnabled(&cfg.Collectors.Disk.Enabled, profile.Disk)
	setDefaultEnabled(&cfg.Collectors.Filesystem.Enabled, profile.Filesystem)
	setDefaultEnabled(&cfg.Collectors.Network.Enabled, profile.Network)
	setDefaultEnabled(&cfg.Collectors.Process.Enabled, profile.Process)
	setDefaultEnabled(&cfg.Collectors.Kubernetes.Enabled, profile.Kubernetes)

	// Default to ALL processes whenever mode is
	// unset — independent of `enabled`, which the installer's config sets explicitly
	// (the collector otherwise falls back to top-N). An explicit `mode:` wins.
	if cfg.Collectors.Process.Mode == "" {
		cfg.Collectors.Process.Mode = "all"
	}

	applyIntervalDefaults(cfg)
	applyLogDefaults(cfg)

	return nil
}

// applyIntervalDefaults sets the rich per-collector scrape intervals. The binary
// is the single source of truth for defaults; these apply only when neither a
// global nor a per-collector interval is configured, so explicit config always
// wins. ResolveInterval's flat 10s stays as the final net for anything unset here.
func applyIntervalDefaults(cfg *Config) {
	if cfg.Interval != 0 {
		return // an explicit global interval wins over the per-collector defaults
	}
	setDefaultInterval(&cfg.Collectors.Host.Interval, 5*time.Second)
	setDefaultInterval(&cfg.Collectors.Network.Interval, 5*time.Second)
	setDefaultInterval(&cfg.Collectors.Disk.Interval, 10*time.Second)
	setDefaultInterval(&cfg.Collectors.Filesystem.Interval, 10*time.Second)
	setDefaultInterval(&cfg.Collectors.Process.Interval, 10*time.Second)
	setDefaultInterval(&cfg.Collectors.Kubernetes.Interval, 15*time.Second)
	setDefaultInterval(&cfg.Collectors.Smart.Interval, 5*time.Minute)
	setDefaultInterval(&cfg.Collectors.Raid.Interval, 60*time.Second)
}

func unknownProfileError(name string) error {
	return fmt.Errorf("unknown profile %q (must be one of: %s)", name, strings.Join(profileNames(), ", "))
}

func profileNames() []string {
	names := make([]string, 0, len(profiles))
	for name := range profiles {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func setDefaultInterval(p *time.Duration, d time.Duration) {
	if *p == 0 {
		*p = d
	}
}

// defaultLogFiles are the common system logs tailed by default on a host install.
// All UNATTRIBUTED (infrastructure, reachable from the host) — never placed in a
// Project. The `source` label is informational only (not identity attribution).
//
// Authentication logs are deliberately absent: auth.log records sudo invocations
// with their arguments, so collecting it by default means collecting whatever a
// customer typed on a sudo line. These four describe the health of the machine;
// that one describes who entered it.
var defaultLogFiles = []struct{ path, source string }{
	{"/var/log/syslog", "syslog"},
	{"/var/log/messages", "syslog"}, // RHEL/CentOS/Fedora equivalent
	{"/var/log/kern.log", "kernel"},
	{"/var/log/dpkg.log", "dpkg"},
}

// applyLogDefaults applies the ADDITIVE system-log defaults on a host install.
// Each group is an independent, default-ON toggle; explicit operator config is
// added on top, not replaced. K8s profiles are excluded (their logs come from the
// container-log enricher). The service-log auto-detect is gated in main.go on
// CollectServiceLogs(); the all-units-vs-filter + attribution decision is in main.go.
func applyLogDefaults(cfg *Config) {
	if !cfg.IsHostInstall() {
		return
	}
	// Common /var/log files — appended unless the operator already configured that
	// exact path (their entry wins, keeping its labels/service/project).
	if cfg.Logs.CollectSystemFiles() {
		existing := make(map[string]bool, len(cfg.Logs.Paths))
		for _, p := range cfg.Logs.Paths {
			existing[p.Path] = true
		}
		for _, f := range defaultLogFiles {
			if existing[f.path] {
				continue
			}
			cfg.Logs.Paths = append(cfg.Logs.Paths, LogPath{
				Path:   f.path,
				Labels: map[string]string{"source": f.source},
				Parser: "auto",
			})
		}
	}
	if cfg.Logs.Journald.CollectAllUnits() {
		setDefaultEnabled(&cfg.Logs.Journald.Enabled, true)
	}
}

// setDefaultEnabled fills in the profile's value where the operator wrote no
// `enabled` key. A written value — true or false — is left alone.
func setDefaultEnabled(enabled **bool, profileDefault bool) {
	if *enabled == nil {
		*enabled = boolPtr(profileDefault)
	}
}

// isValidProfile checks if a profile name is valid.
func isValidProfile(name string) bool {
	_, ok := profiles[name]
	return ok
}
