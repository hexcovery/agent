package config

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestApplyProfileDefaults(t *testing.T) {
	tests := []struct {
		name    string
		profile string
		input   *Config
		want    CollectorConfigs
		wantErr bool
	}{
		{
			name:    "linux profile",
			profile: "linux",
			input:   &Config{},
			want: CollectorConfigs{
				Host:       CollectorConfig{Enabled: boolPtr(true)},
				Disk:       CollectorConfig{Enabled: boolPtr(true)},
				Filesystem: CollectorConfig{Enabled: boolPtr(true)},
				Network:    CollectorConfig{Enabled: boolPtr(true)},
				Process: ProcessConfig{
					CollectorConfig: CollectorConfig{Enabled: boolPtr(true)},
					Mode:            "all",
				},
				Kubernetes: KubernetesConfig{
					CollectorConfig: CollectorConfig{Enabled: boolPtr(false)},
				},
			},
			wantErr: false,
		},
		{
			name:    "bare-metal profile",
			profile: "bare-metal",
			input:   &Config{},
			want: CollectorConfigs{
				Host:       CollectorConfig{Enabled: boolPtr(true)},
				Disk:       CollectorConfig{Enabled: boolPtr(true)},
				Filesystem: CollectorConfig{Enabled: boolPtr(true)},
				Network:    CollectorConfig{Enabled: boolPtr(true)},
				Process: ProcessConfig{
					CollectorConfig: CollectorConfig{Enabled: boolPtr(true)},
					Mode:            "all",
				},
				Kubernetes: KubernetesConfig{
					CollectorConfig: CollectorConfig{Enabled: boolPtr(true)},
				},
			},
			wantErr: false,
		},
		{
			name:    "eks profile",
			profile: "eks",
			input:   &Config{},
			want: CollectorConfigs{
				Host:       CollectorConfig{Enabled: boolPtr(false)},
				Disk:       CollectorConfig{Enabled: boolPtr(false)},
				Filesystem: CollectorConfig{Enabled: boolPtr(false)},
				Network:    CollectorConfig{Enabled: boolPtr(false)},
				Process: ProcessConfig{
					CollectorConfig: CollectorConfig{Enabled: boolPtr(false)},
					Mode:            "all",
				},
				Kubernetes: KubernetesConfig{
					CollectorConfig: CollectorConfig{Enabled: boolPtr(true)},
				},
			},
			wantErr: false,
		},
		{
			name:    "gke profile",
			profile: "gke",
			input:   &Config{},
			want: CollectorConfigs{
				Host:       CollectorConfig{Enabled: boolPtr(false)},
				Disk:       CollectorConfig{Enabled: boolPtr(false)},
				Filesystem: CollectorConfig{Enabled: boolPtr(false)},
				Network:    CollectorConfig{Enabled: boolPtr(false)},
				Process: ProcessConfig{
					CollectorConfig: CollectorConfig{Enabled: boolPtr(false)},
					Mode:            "all",
				},
				Kubernetes: KubernetesConfig{
					CollectorConfig: CollectorConfig{Enabled: boolPtr(true)},
				},
			},
			wantErr: false,
		},
		{
			name:    "aks profile",
			profile: "aks",
			input:   &Config{},
			want: CollectorConfigs{
				Host:       CollectorConfig{Enabled: boolPtr(false)},
				Disk:       CollectorConfig{Enabled: boolPtr(false)},
				Filesystem: CollectorConfig{Enabled: boolPtr(false)},
				Network:    CollectorConfig{Enabled: boolPtr(false)},
				Process: ProcessConfig{
					CollectorConfig: CollectorConfig{Enabled: boolPtr(false)},
					Mode:            "all",
				},
				Kubernetes: KubernetesConfig{
					CollectorConfig: CollectorConfig{Enabled: boolPtr(true)},
				},
			},
			wantErr: false,
		},
		{
			name:    "invalid profile",
			profile: "invalid",
			input:   &Config{},
			wantErr: true,
		},
		{
			name:    "no profile",
			profile: "",
			input:   &Config{},
			want: CollectorConfigs{
				Host:       CollectorConfig{Enabled: boolPtr(false)},
				Disk:       CollectorConfig{Enabled: boolPtr(false)},
				Filesystem: CollectorConfig{Enabled: boolPtr(false)},
				Network:    CollectorConfig{Enabled: boolPtr(false)},
				Process: ProcessConfig{
					CollectorConfig: CollectorConfig{Enabled: boolPtr(false)},
				},
				Kubernetes: KubernetesConfig{
					CollectorConfig: CollectorConfig{Enabled: boolPtr(false)},
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.input.Profile = tt.profile
			err := applyProfileDefaults(tt.input)
			if (err != nil) != tt.wantErr {
				t.Errorf("applyProfileDefaults() error = %v, wantErr %v", err, tt.wantErr)
				return
			}
			if tt.wantErr {
				return
			}

			enabled := []struct {
				name      string
				got, want bool
			}{
				{"Host.Enabled", tt.input.Collectors.Host.IsEnabled(), tt.want.Host.IsEnabled()},
				{"Disk.Enabled", tt.input.Collectors.Disk.IsEnabled(), tt.want.Disk.IsEnabled()},
				{"Filesystem.Enabled", tt.input.Collectors.Filesystem.IsEnabled(), tt.want.Filesystem.IsEnabled()},
				{"Network.Enabled", tt.input.Collectors.Network.IsEnabled(), tt.want.Network.IsEnabled()},
				{"Process.Enabled", tt.input.Collectors.Process.IsEnabled(), tt.want.Process.IsEnabled()},
				{"Kubernetes.Enabled", tt.input.Collectors.Kubernetes.IsEnabled(), tt.want.Kubernetes.IsEnabled()},
			}
			for _, c := range enabled {
				if c.got != c.want {
					t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
				}
			}

			if tt.input.Collectors.Process.Mode != tt.want.Process.Mode {
				t.Errorf("Process.Mode = %v, want %v", tt.input.Collectors.Process.Mode, tt.want.Process.Mode)
			}
			if tt.input.Collectors.Process.TopN != tt.want.Process.TopN {
				t.Errorf("Process.TopN = %v, want %v", tt.input.Collectors.Process.TopN, tt.want.Process.TopN)
			}
		})
	}
}

// `enabled` takes its default from the profile and an explicit value overrides
// it — including false, which a plain bool could not express: "the operator
// wrote false" and "the operator wrote nothing" were the same zero value, so
// turning a collector off on a profile that wants it on handed back the
// profile's own default and the collector kept running.
func TestExplicitEnabledOverridesProfile(t *testing.T) {
	tests := []struct {
		name    string
		profile string
		enabled *bool
		want    bool
	}{
		{"explicit false beats a profile that enables", "linux", boolPtr(false), false},
		{"explicit true beats a profile that disables", "eks", boolPtr(true), true},
		{"absent follows the profile that enables", "linux", nil, true},
		{"absent follows the profile that disables", "eks", nil, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{Profile: tt.profile}
			cfg.Collectors.Process.Enabled = tt.enabled
			if err := applyProfileDefaults(cfg); err != nil {
				t.Fatalf("applyProfileDefaults: %v", err)
			}
			if got := cfg.Collectors.Process.IsEnabled(); got != tt.want {
				t.Errorf("Process.IsEnabled() = %v, want %v", got, tt.want)
			}
		})
	}
}

// An interval says how often a collector runs, never whether it runs: only
// `enabled` decides that, and where it is absent the profile does.
func TestIntervalDoesNotDecideEnabled(t *testing.T) {
	cfg := &Config{Profile: "linux"}
	cfg.Collectors.Disk.Interval = 30 * time.Second

	if err := applyProfileDefaults(cfg); err != nil {
		t.Fatalf("applyProfileDefaults: %v", err)
	}

	if !cfg.Collectors.Disk.IsEnabled() {
		t.Error("Disk.IsEnabled() = false, want true — the linux profile enables disk")
	}
	if got := cfg.Collectors.Disk.Interval; got != 30*time.Second {
		t.Errorf("Disk.Interval = %v, want the configured 30s", got)
	}
}

func TestApplyProfileDefaults_IntervalDefaults(t *testing.T) {
	cfg := &Config{Profile: "linux"} // nothing set → rich per-collector defaults
	if err := applyProfileDefaults(cfg); err != nil {
		t.Fatal(err)
	}
	want := map[string]time.Duration{
		"host":       5 * time.Second,
		"network":    5 * time.Second,
		"disk":       10 * time.Second,
		"filesystem": 10 * time.Second,
		"process":    10 * time.Second,
		"kubernetes": 15 * time.Second,
		"smart":      5 * time.Minute,
		"raid":       60 * time.Second,
	}
	got := map[string]time.Duration{
		"host":       cfg.Collectors.Host.Interval,
		"network":    cfg.Collectors.Network.Interval,
		"disk":       cfg.Collectors.Disk.Interval,
		"filesystem": cfg.Collectors.Filesystem.Interval,
		"process":    cfg.Collectors.Process.Interval,
		"kubernetes": cfg.Collectors.Kubernetes.Interval,
		"smart":      cfg.Collectors.Smart.Interval,
		"raid":       cfg.Collectors.Raid.Interval,
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s interval = %v, want %v", k, got[k], w)
		}
	}
}

func TestApplyProfileDefaults_GlobalIntervalWins(t *testing.T) {
	cfg := &Config{Profile: "linux", Interval: 30 * time.Second}
	if err := applyProfileDefaults(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Collectors.Host.Interval != 0 {
		t.Errorf("host interval = %v, want 0 (explicit global wins; per-collector left unset)", cfg.Collectors.Host.Interval)
	}
}

func TestApplyProfileDefaults_ExplicitIntervalPreserved(t *testing.T) {
	cfg := &Config{Profile: "linux"}
	cfg.Collectors.Disk.Interval = 60 * time.Second
	if err := applyProfileDefaults(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Collectors.Disk.Interval != 60*time.Second {
		t.Errorf("disk interval = %v, want 60s (explicit preserved)", cfg.Collectors.Disk.Interval)
	}
	if cfg.Collectors.Host.Interval != 5*time.Second {
		t.Errorf("host interval = %v, want the 5s default", cfg.Collectors.Host.Interval)
	}
}

func TestApplyProfileDefaults_LogDefaults_HostProfile(t *testing.T) {
	cfg := &Config{Profile: "linux"} // empty logs → defaults on
	if err := applyProfileDefaults(cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.Logs.Journald.ShouldStart() {
		t.Error("journald should be enabled by default on a host install")
	}
	if len(cfg.Logs.Journald.Units) != 0 {
		t.Error("journald units should be empty (= all units)")
	}
	if len(cfg.Logs.Paths) != len(defaultLogFiles) {
		t.Fatalf("got %d default log paths, want %d", len(cfg.Logs.Paths), len(defaultLogFiles))
	}
	for _, p := range cfg.Logs.Paths {
		if p.Service != "" || p.Project != "" {
			t.Errorf("default log %q must be unattributed, got service=%q project=%q", p.Path, p.Service, p.Project)
		}
	}
}

func TestApplyProfileDefaults_LogDefaults_NotForK8s(t *testing.T) {
	cfg := &Config{Profile: "eks"} // host disabled → no host log defaults
	if err := applyProfileDefaults(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Logs.Journald.ShouldStart() || len(cfg.Logs.Paths) != 0 {
		t.Error("K8s profile must not get host journald/file log defaults")
	}
}

func TestApplyProfileDefaults_LogDefaults_Additive(t *testing.T) {
	// An explicit attributed path COEXISTS with the system defaults (additive).
	cfg := &Config{Profile: "linux"}
	cfg.Logs.Paths = []LogPath{{Path: "/var/log/myapp.log", Service: "myapp", Project: "shop"}}
	if err := applyProfileDefaults(cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Logs.Paths) != 1+len(defaultLogFiles) {
		t.Fatalf("got %d paths, want explicit + %d system defaults", len(cfg.Logs.Paths), len(defaultLogFiles))
	}
	if cfg.Logs.Paths[0].Path != "/var/log/myapp.log" || cfg.Logs.Paths[0].Project != "shop" {
		t.Errorf("explicit path + attribution must be preserved, got %+v", cfg.Logs.Paths[0])
	}
	if !cfg.Logs.Journald.ShouldStart() {
		t.Error("journald should still be enabled (all_units default) alongside the explicit path")
	}
}

func TestJournaldEnabledFalseTurnsItOff(t *testing.T) {
	cfg := &Config{Profile: "linux"}
	cfg.Logs.Journald.Enabled = boolPtr(false)
	if err := applyProfileDefaults(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Logs.Journald.ShouldStart() {
		t.Error("journald runs although logs.journald.enabled is false")
	}
}

func TestApplyProfileDefaults_LogDefaults_ExplicitOverridesDefaultFile(t *testing.T) {
	// An explicit path that IS a default file wins (no duplicate), keeping its attribution.
	cfg := &Config{Profile: "linux"}
	cfg.Logs.Paths = []LogPath{{Path: "/var/log/syslog", Service: "sys", Project: "infra"}}
	if err := applyProfileDefaults(cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Logs.Paths) != len(defaultLogFiles) {
		t.Fatalf("got %d paths, want %d (explicit syslog dedups one default)", len(cfg.Logs.Paths), len(defaultLogFiles))
	}
	n := 0
	for _, p := range cfg.Logs.Paths {
		if p.Path == "/var/log/syslog" {
			n++
			if p.Project != "infra" {
				t.Errorf("explicit syslog attribution lost: %+v", p)
			}
		}
	}
	if n != 1 {
		t.Errorf("/var/log/syslog appears %d times, want 1 (explicit wins)", n)
	}
}

func TestApplyProfileDefaults_LogDefaults_Toggles(t *testing.T) {
	off := false
	cfg := &Config{Profile: "linux"}
	cfg.Logs.SystemDefaults = &off
	cfg.Logs.Journald.AllUnits = &off
	if err := applyProfileDefaults(cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Logs.Paths) != 0 {
		t.Errorf("system_defaults:false must add no files, got %d", len(cfg.Logs.Paths))
	}
	if cfg.Logs.Journald.ShouldStart() {
		t.Error("all_units:false must not enable journald by default")
	}
}

// The system-log defaults are what a host sends before anyone configures
// anything, so the bar for adding one is what it costs a customer who never
// asked. Authentication logs fail that bar: auth.log records every sudo
// invocation WITH its arguments, API keys passed on a sudo command line
// included.
//
// Anyone who wants it adds two lines to logs.paths.
func TestSystemLogDefaultsCollectNoAuthenticationLogs(t *testing.T) {
	var cfg Config
	cfg.Profile = "linux"
	if err := applyProfileDefaults(&cfg); err != nil {
		t.Fatal(err)
	}
	for _, p := range cfg.Logs.Paths {
		switch p.Path {
		case "/var/log/auth.log", "/var/log/secure", "/var/log/audit/audit.log":
			t.Errorf("%s is collected by default: it carries sudo argv, usernames and source IPs", p.Path)
		}
	}
}

// The public "what the agent collects" page lists the default log files by name.
// A page that quietly stops matching the binary is worse than no page: a customer
// reads it to decide whether to install, and a security review reads it to decide
// whether to let them. This fails when the two drift apart, in either direction.
func TestPublicPageListsTheRealLogDefaults(t *testing.T) {
	docs := os.Getenv("HEXCOVERY_DOCS_DIR")
	if docs == "" {
		t.Skip("HEXCOVERY_DOCS_DIR is not set: the source of docs.hexcovery.com is not in this repository")
	}
	page := filepath.Join(docs, "data-collection", "what-the-agent-collects.md")
	data, err := os.ReadFile(page)
	if err != nil {
		t.Fatalf("read %s: %v", page, err)
	}
	text := string(data)

	for _, f := range defaultLogFiles {
		if !strings.Contains(text, f.path) {
			t.Errorf("the agent tails %s by default, the public page does not list it", f.path)
		}
	}

	// The reverse: a path the page promises and the binary no longer reads.
	listed := regexp.MustCompile(`(?m)^- `+"`"+`(/var/log/\S+?)`+"`"+`$`).FindAllStringSubmatch(text, -1)
	if len(listed) == 0 {
		t.Fatal("no log paths found on the page — the format changed and this test stopped checking anything")
	}
	for _, m := range listed {
		found := false
		for _, f := range defaultLogFiles {
			if f.path == m[1] {
				found = true
			}
		}
		if !found {
			t.Errorf("the public page lists %s as a default, the binary does not tail it", m[1])
		}
	}
}
