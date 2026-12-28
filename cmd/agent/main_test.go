package main

import (
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/hexcovery/agent/internal/collector/logs"
	"github.com/hexcovery/agent/internal/config"
)

// TestBuildLogPathConfigs_NoGlobalFallback pins that per-path Service /
// Project are the ONLY source of identity attribution for tailed files: a
// path without them stays unattributed. A global default would attribute
// system logs such as /var/log/fail2ban.log to whatever app the host runs
// and pollute the Projects page with system events.
//
// The naming is asymmetric on purpose: the operator-facing config.LogPath
// field is `Project` (the dashboard's vocabulary), the internal
// logs.PathConfig field is `ServiceNamespace` because it maps to the OTel
// `service.namespace` attribute on the wire; buildLogPathConfigs bridges them.
func TestBuildLogPathConfigs_NoGlobalFallback(t *testing.T) {
	cases := []struct {
		name string
		in   config.LogsConfig
		want []logs.PathConfig
	}{
		{
			name: "per-path service preserved",
			in: config.LogsConfig{
				Paths: []config.LogPath{
					{Path: "/var/log/myapp/*.log", Service: "myapp", Project: "ecommerce"},
				},
			},
			want: []logs.PathConfig{
				{Path: "/var/log/myapp/*.log", Service: "myapp", ServiceNamespace: "ecommerce"},
			},
		},
		{
			name: "no override → empty service, never inherited",
			in: config.LogsConfig{
				Paths: []config.LogPath{
					{Path: "/var/log/fail2ban.log"},
				},
			},
			want: []logs.PathConfig{
				{Path: "/var/log/fail2ban.log", Service: "", ServiceNamespace: ""},
			},
		},
		{
			name: "mixed: only paths with explicit override get attribution",
			in: config.LogsConfig{
				Paths: []config.LogPath{
					{Path: "/var/log/myapp/*.log", Service: "myapp", Project: "ecommerce"},
					{Path: "/var/log/syslog"},
					{Path: "/var/log/fail2ban.log"},
				},
			},
			want: []logs.PathConfig{
				{Path: "/var/log/myapp/*.log", Service: "myapp", ServiceNamespace: "ecommerce"},
				{Path: "/var/log/syslog", Service: "", ServiceNamespace: ""},
				{Path: "/var/log/fail2ban.log", Service: "", ServiceNamespace: ""},
			},
		},
		{
			name: "labels passed through verbatim",
			in: config.LogsConfig{
				Paths: []config.LogPath{
					{Path: "/var/log/x.log", Labels: map[string]string{"env": "prod"}},
				},
			},
			want: []logs.PathConfig{
				{Path: "/var/log/x.log", Labels: map[string]string{"env": "prod"}, Service: "", ServiceNamespace: ""},
			},
		},
		{
			name: "empty input → empty output (not nil-vs-empty fragility)",
			in:   config.LogsConfig{},
			want: []logs.PathConfig{},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := buildLogPathConfigs(&c.in)
			if len(got) != len(c.want) {
				t.Fatalf("len = %d, want %d", len(got), len(c.want))
			}
			for i := range got {
				if got[i].Path != c.want[i].Path {
					t.Errorf("[%d].Path = %q, want %q", i, got[i].Path, c.want[i].Path)
				}
				if got[i].Service != c.want[i].Service {
					t.Errorf("[%d].Service = %q, want %q", i, got[i].Service, c.want[i].Service)
				}
				if got[i].ServiceNamespace != c.want[i].ServiceNamespace {
					t.Errorf("[%d].ServiceNamespace = %q, want %q", i, got[i].ServiceNamespace, c.want[i].ServiceNamespace)
				}
				// Labels are a map; we only check key-by-key when set.
				for k, v := range c.want[i].Labels {
					if got[i].Labels[k] != v {
						t.Errorf("[%d].Labels[%q] = %q, want %q", i, k, got[i].Labels[k], v)
					}
				}
			}
		})
	}
}

// TestBuildJournaldUnitFilter pins the unit-name → journalctl filter
// translation. The operator may write "shop" or
// "shop.service" indifferently; we normalise to the bare name
// for the --unit= filter (journalctl resolves both forms, but keeping
// the filter slice canonical means logs from log messages comparing
// filter membership to entry.Unit also work after the same
// normalisation).
func TestBuildJournaldUnitFilter(t *testing.T) {
	cases := []struct {
		name string
		in   []config.JournaldUnit
		want []string
	}{
		{
			name: "nil input → nil",
			in:   nil,
			want: nil,
		},
		{
			name: "bare names preserved",
			in: []config.JournaldUnit{
				{Name: "sshd"},
				{Name: "nginx"},
			},
			want: []string{"sshd", "nginx"},
		},
		{
			name: ".service suffix stripped",
			in: []config.JournaldUnit{
				{Name: "shop.service"},
				{Name: "fail2ban.service"},
			},
			want: []string{"shop", "fail2ban"},
		},
		{
			name: "mixed forms normalised to bare",
			in: []config.JournaldUnit{
				{Name: "shop.service"},
				{Name: "sshd"},
				{Name: "fail2ban.service"},
			},
			want: []string{"shop", "sshd", "fail2ban"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := buildJournaldUnitFilter(c.in)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// TestBuildJournaldUnitAttrs pins the unit-name → attribution map
// build. Three contracts:
//
//  1. Only units with at least one of (Service, Project) non-empty
//     end up in the map. Units listed without attribution are tailed
//     (via the filter) but their log lines stay unattributed — that's
//     the explicit-or-nothing semantic.
//  2. Map keys are normalised (no `.service` suffix). processLine
//     normalises the entry.Unit the same way before lookup, so the
//     two sides match.
//  3. The internal type field for the OTel `service.namespace`
//     attribute is `Project` (matching the config key and the
//     dashboard's vocabulary). The wire-side mapping happens inside
//     processLine.
func TestBuildJournaldUnitAttrs(t *testing.T) {
	cases := []struct {
		name string
		in   []config.JournaldUnit
		want map[string]logs.UnitAttribution
	}{
		{
			name: "empty input → empty map",
			in:   nil,
			want: map[string]logs.UnitAttribution{},
		},
		{
			name: "only fully-unattributed units → empty map",
			in: []config.JournaldUnit{
				{Name: "sshd"},
				{Name: "fail2ban"},
			},
			want: map[string]logs.UnitAttribution{},
		},
		{
			name: "attributed unit picked up, key normalised",
			in: []config.JournaldUnit{
				{Name: "shop.service", Service: "shop", Project: "shop"},
			},
			want: map[string]logs.UnitAttribution{
				"shop": {Service: "shop", Project: "shop"},
			},
		},
		{
			name: "partial attribution (service only) still indexed",
			in: []config.JournaldUnit{
				{Name: "caddy", Service: "caddy"},
			},
			want: map[string]logs.UnitAttribution{
				"caddy": {Service: "caddy"},
			},
		},
		{
			name: "mixed: only attributed units in map",
			in: []config.JournaldUnit{
				{Name: "shop", Service: "shop", Project: "shop"},
				{Name: "sshd"},
				{Name: "fail2ban"},
				{Name: "caddy.service", Service: "caddy", Project: "web"},
			},
			want: map[string]logs.UnitAttribution{
				"shop":  {Service: "shop", Project: "shop"},
				"caddy": {Service: "caddy", Project: "web"},
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := buildJournaldUnitAttrs(c.in)
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestAutodetectServiceLogPaths(t *testing.T) {
	// Pretend nginx + postgres logs exist; mysql/apache/docker don't.
	present := map[string]bool{
		"/var/log/nginx/access.log": true,
		"/var/log/nginx/error.log":  true,
		"/var/log/postgresql/*.log": true,
	}
	exists := func(p string) bool { return present[p] }

	// The operator already configured the nginx access log under a project —
	// auto-detect must NOT duplicate it.
	existing := []logs.PathConfig{
		{Path: "/var/log/nginx/access.log", Service: "nginx", ServiceNamespace: "web"},
	}

	got := autodetectServiceLogPaths(existing, exists)

	// Expect nginx error.log + postgres glob, each service-only, no namespace.
	wantPaths := map[string]string{
		"/var/log/nginx/error.log":  "nginx",
		"/var/log/postgresql/*.log": "postgresql",
	}
	if len(got) != len(wantPaths) {
		t.Fatalf("got %d auto-detected paths, want %d: %+v", len(got), len(wantPaths), got)
	}
	for _, p := range got {
		svc, ok := wantPaths[p.Path]
		if !ok {
			t.Errorf("unexpected auto-detected path %q", p.Path)
		}
		if p.Service != svc {
			t.Errorf("path %q service = %q, want %q", p.Path, p.Service, svc)
		}
		if p.ServiceNamespace != "" {
			t.Errorf("path %q must have NO project, got %q", p.Path, p.ServiceNamespace)
		}
	}
}

// systemd and sensors are the two collectors with no config key of their own:
// they follow collectors.host.enabled and tick at a cadence written in the
// table, which means nothing in config.example.yaml or the docs can be checked
// against them. This is the only place that says what they are.
func TestSystemdAndSensorsRideOnTheHostCollector(t *testing.T) {
	defs := func(hostEnabled bool) map[string]systemCollectorDef {
		cfg := &config.Config{}
		cfg.Collectors.Host.Enabled = &hostEnabled
		out := map[string]systemCollectorDef{}
		for _, d := range systemCollectorDefs(cfg, nil, uuid.Nil, "h") {
			out[d.name] = d
		}
		return out
	}

	on := defs(true)
	for name, want := range map[string]time.Duration{
		"systemd": 30 * time.Second,
		"sensors": 60 * time.Second,
	} {
		d, ok := on[name]
		if !ok {
			t.Fatalf("%s is not registered at all", name)
		}
		if !d.enabled {
			t.Errorf("%s is off while the host collector is on", name)
		}
		if d.interval != want {
			t.Errorf("%s cadence = %v, want %v", name, d.interval, want)
		}
	}

	off := defs(false)
	for _, name := range []string{"systemd", "sensors"} {
		if off[name].enabled {
			t.Errorf("%s stays on with the host collector off", name)
		}
	}
}

// In a container reading the host through a host root there is no systemctl
// and no path to the host's systemd: units are not attempted. The filesystems it
// sees mounted are its own. Sensors read the kernel's sysfs, which a container
// sees too.
func TestHostRootSkipsWhatAContainerCannotSee(t *testing.T) {
	on := true
	cfg := &config.Config{HostRoot: "/host"}
	cfg.Collectors.Host.Enabled = &on
	cfg.Collectors.Filesystem.Enabled = &on
	got := map[string]bool{}
	for _, d := range systemCollectorDefs(cfg, nil, uuid.Nil, "h") {
		got[d.name] = d.enabled
	}
	if got["systemd"] || got["filesystem"] {
		t.Errorf("systemd/filesystem are attempted under a host root: %v", got)
	}
	if !got["sensors"] || !got["host"] {
		t.Errorf("host/sensors off under a host root: %v", got)
	}
}
