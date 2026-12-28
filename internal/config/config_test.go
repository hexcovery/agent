package config

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadConfig(t *testing.T) {
	// Create temp config file
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")

	yamlContent := `
server:
  endpoint: "localhost:9090"
  api_key: "test-key"
  tls: false

profile: linux
interval: 15s

collectors:
  host:
    enabled: true
    interval: 10s
  disk:
    enabled: true
    interval: 20s
  filesystem:
    enabled: true
  network:
    enabled: false
    interval: 10s
  process:
    enabled: true
    mode: top
    top_n: 50
  kubernetes:
    enabled: false

logs:
  paths:
    - path: /var/log/syslog
      labels:
        source: syslog
      parser: auto
  journald:
    enabled: false
    units: []
`

	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	assertLoadedValues(t, cfg)
	assertExplicitSyslogFirst(t, cfg)
}

// assertLoadedValues pins every scalar the YAML in TestLoadConfig sets.
func assertLoadedValues(t *testing.T, cfg *Config) {
	t.Helper()
	checks := []struct {
		name      string
		got, want any
	}{
		{"server.endpoint", cfg.Server.Endpoint, "localhost:9090"},
		{"server.api_key", cfg.Server.APIKey, "test-key"},
		{"server.tls", cfg.Server.TLS, false},
		{"profile", cfg.Profile, "linux"},
		{"interval", cfg.Interval, 15 * time.Second},
		{"host.enabled", cfg.Collectors.Host.IsEnabled(), true},
		{"host.interval", cfg.Collectors.Host.Interval, 10 * time.Second},
		{"disk.interval", cfg.Collectors.Disk.Interval, 20 * time.Second},
		{"network.enabled", cfg.Collectors.Network.IsEnabled(), false},
		{"process.mode", cfg.Collectors.Process.Mode, "top"},
		{"process.top_n", cfg.Collectors.Process.TopN, 50},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}

// assertExplicitSyslogFirst: the explicit /var/log/syslog path loads (parser
// auto) and stays first; the additive system-file defaults follow it, and
// dedup means the explicit entry wins rather than being duplicated.
func assertExplicitSyslogFirst(t *testing.T, cfg *Config) {
	t.Helper()
	if len(cfg.Logs.Paths) <= 1 {
		t.Fatalf("len(logs.paths) = %d, want the explicit path + the additive system defaults", len(cfg.Logs.Paths))
	}
	if cfg.Logs.Paths[0].Path != "/var/log/syslog" {
		t.Errorf("logs.paths[0].path = %s, want /var/log/syslog", cfg.Logs.Paths[0].Path)
	}
	if cfg.Logs.Paths[0].Parser != "auto" {
		t.Errorf("logs.paths[0].parser = %s, want auto", cfg.Logs.Paths[0].Parser)
	}
	syslogCount := 0
	for _, p := range cfg.Logs.Paths {
		if p.Path == "/var/log/syslog" {
			syslogCount++
		}
	}
	if syslogCount != 1 {
		t.Errorf("/var/log/syslog appears %d times, want exactly 1 (explicit wins, no default dup)", syslogCount)
	}
}

func TestLogToggleDefaults(t *testing.T) {
	tru, fls := true, false
	cases := []struct {
		name               string
		lc                 LogsConfig
		sys, svc, allUnits bool
	}{
		{name: "nil → all default true", lc: LogsConfig{}, sys: true, svc: true, allUnits: true},
		{
			name: "explicit false", sys: false, svc: false, allUnits: false,
			lc: LogsConfig{SystemDefaults: &fls, ServiceDefaults: &fls, Journald: JournaldConfig{AllUnits: &fls}},
		},
		{
			name: "explicit true", sys: true, svc: true, allUnits: true,
			lc: LogsConfig{SystemDefaults: &tru, ServiceDefaults: &tru, Journald: JournaldConfig{AllUnits: &tru}},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := c.lc.CollectSystemFiles(); got != c.sys {
				t.Errorf("CollectSystemFiles = %v, want %v", got, c.sys)
			}
			if got := c.lc.CollectServiceLogs(); got != c.svc {
				t.Errorf("CollectServiceLogs = %v, want %v", got, c.svc)
			}
			if got := c.lc.Journald.CollectAllUnits(); got != c.allUnits {
				t.Errorf("CollectAllUnits = %v, want %v", got, c.allUnits)
			}
		})
	}
}

// Operators declare per-path / per-unit attribution with the `project:` YAML
// key (matching the dashboard's Projects page). Loading must populate the
// Project field on both LogPath and JournaldUnit.
func TestLoadConfig_ProjectKey(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")

	yamlContent := `
server:
  endpoint: "localhost:9090"
  api_key: "test-key"

profile: linux

logs:
  paths:
    - path: /var/log/myapp/*.log
      service: myapp
      project: ecommerce
  journald:
    enabled: true
    units:
      - name: shop.service
        service: shop
        project: shop
`

	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	// The explicit attributed path loads first; the additive system defaults follow.
	if len(cfg.Logs.Paths) < 1 {
		t.Fatalf("len(logs.paths) = %d, want the explicit path (+ additive defaults)", len(cfg.Logs.Paths))
	}
	if cfg.Logs.Paths[0].Project != "ecommerce" {
		t.Errorf("logs.paths[0].project = %q, want ecommerce", cfg.Logs.Paths[0].Project)
	}

	if len(cfg.Logs.Journald.Units) != 1 {
		t.Fatalf("len(logs.journald.units) = %d, want 1", len(cfg.Logs.Journald.Units))
	}
	if cfg.Logs.Journald.Units[0].Project != "shop" {
		t.Errorf("logs.journald.units[0].project = %q, want shop", cfg.Logs.Journald.Units[0].Project)
	}
}

func TestKubernetesRole(t *testing.T) {
	node := KubernetesConfig{}
	if node.IsClusterRole() {
		t.Error("empty role must default to node, not cluster")
	}
	cluster := KubernetesConfig{Role: K8sRoleCluster}
	if !cluster.IsClusterRole() {
		t.Error("role=cluster must report IsClusterRole")
	}

	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("server:\n  endpoint: \"localhost:9090\"\n  api_key: \"k\"\nprofile: eks\n"), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	t.Setenv("HEXCOVERY_K8S_ROLE", "cluster")
	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !cfg.Collectors.Kubernetes.IsClusterRole() {
		t.Errorf("HEXCOVERY_K8S_ROLE=cluster should set cluster role, got %q", cfg.Collectors.Kubernetes.Role)
	}
}

func TestEnvOverrides(t *testing.T) {
	tmpDir := t.TempDir()
	cfgPath := filepath.Join(tmpDir, "config.yaml")

	yamlContent := `
server:
  endpoint: "localhost:9090"
  api_key: "original-key"
  tls: false
profile: linux
`

	if err := os.WriteFile(cfgPath, []byte(yamlContent), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	// Set env overrides
	t.Setenv("HEXCOVERY_API_KEY", "env-key")
	t.Setenv("HEXCOVERY_SERVER_ENDPOINT", "remote:9090")
	t.Setenv("HEXCOVERY_SERVER_TLS", "true")
	t.Setenv("HEXCOVERY_PROFILE", "eks")
	t.Setenv("HEXCOVERY_INTERVAL", "30s")
	t.Setenv("HEXCOVERY_SERVICE", "my-app")
	t.Setenv("HEXCOVERY_SERVICE_NAMESPACE", "ecommerce")

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	if cfg.Server.APIKey != "env-key" {
		t.Errorf("api_key = %s, want env-key", cfg.Server.APIKey)
	}
	if cfg.Server.Endpoint != "remote:9090" {
		t.Errorf("endpoint = %s, want remote:9090", cfg.Server.Endpoint)
	}
	if !cfg.Server.TLS {
		t.Errorf("tls = false, want true")
	}
	if cfg.Profile != "eks" {
		t.Errorf("profile = %s, want eks", cfg.Profile)
	}
	if cfg.Interval != 30*time.Second {
		t.Errorf("interval = %v, want 30s", cfg.Interval)
	}
	// HEXCOVERY_SERVICE / HEXCOVERY_SERVICE_NAMESPACE reach no config field:
	// they only emit a startup warning.
}

func writeMinimalConfig(t *testing.T) string {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	content := "server:\n  endpoint: \"localhost:9090\"\n  api_key: \"k\"\nprofile: linux\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return cfgPath
}

// An environment override the agent cannot parse is an error that names the
// variable, never a silently ignored value.
func TestEnvOverrides_InvalidValuesAreErrors(t *testing.T) {
	t.Run("HEXCOVERY_SERVER_TLS", func(t *testing.T) {
		t.Setenv("HEXCOVERY_SERVER_TLS", "yes")
		_, err := Load(writeMinimalConfig(t))
		if err == nil || !strings.Contains(err.Error(), "HEXCOVERY_SERVER_TLS") {
			t.Fatalf("Load = %v, want an error naming HEXCOVERY_SERVER_TLS", err)
		}
	})
	t.Run("HEXCOVERY_INTERVAL", func(t *testing.T) {
		t.Setenv("HEXCOVERY_INTERVAL", "10sec")
		_, err := Load(writeMinimalConfig(t))
		if err == nil || !strings.Contains(err.Error(), "HEXCOVERY_INTERVAL") {
			t.Fatalf("Load = %v, want an error naming HEXCOVERY_INTERVAL", err)
		}
	})
}

func TestEnvOverrides_TLSAcceptsBooleanForms(t *testing.T) {
	for _, c := range []struct {
		value string
		want  bool
	}{{"true", true}, {"1", true}, {"TRUE", true}, {"false", false}, {"0", false}} {
		t.Run(c.value, func(t *testing.T) {
			t.Setenv("HEXCOVERY_SERVER_TLS", c.value)
			cfg, err := Load(writeMinimalConfig(t))
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Server.TLS != c.want {
				t.Errorf("tls = %v, want %v", cfg.Server.TLS, c.want)
			}
		})
	}
}

// The deprecation warning must point at the key that exists today.
func TestDeprecatedEnvWarningNamesCurrentKeys(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	t.Setenv("HEXCOVERY_SERVICE", "app")
	t.Setenv("HEXCOVERY_SERVICE_NAMESPACE", "shop")
	if _, err := Load(writeMinimalConfig(t)); err != nil {
		t.Fatalf("Load: %v", err)
	}

	out := buf.String()
	if !strings.Contains(out, "'project:'") {
		t.Errorf("HEXCOVERY_SERVICE_NAMESPACE warning must name the 'project:' key, got %q", out)
	}
	if strings.Contains(out, "service_namespace:") {
		t.Errorf("warning still points at the deprecated service_namespace: key: %q", out)
	}
}

func TestUnknownProfileErrorListsValidProfiles(t *testing.T) {
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	content := "server:\n  endpoint: \"localhost:9090\"\n  api_key: \"k\"\nprofile: foo\n"
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	_, err := Load(cfgPath)
	if err == nil || !strings.Contains(err.Error(), "must be one of") {
		t.Fatalf("Load = %v, want an error listing the valid profiles", err)
	}
}

func TestResolveInterval(t *testing.T) {
	tests := []struct {
		name              string
		globalInterval    time.Duration
		collectorInterval time.Duration
		want              time.Duration
	}{
		{
			name:              "collector-specific",
			globalInterval:    15 * time.Second,
			collectorInterval: 5 * time.Second,
			want:              5 * time.Second,
		},
		{
			name:              "global",
			globalInterval:    15 * time.Second,
			collectorInterval: 0,
			want:              15 * time.Second,
		},
		{
			name:              "built-in default",
			globalInterval:    0,
			collectorInterval: 0,
			want:              10 * time.Second,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := &Config{
				Interval: tt.globalInterval,
			}
			got := cfg.ResolveInterval(tt.collectorInterval)
			if got != tt.want {
				t.Errorf("ResolveInterval() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestValidation(t *testing.T) {
	tests := []struct {
		name    string
		cfg     *Config
		wantErr bool
	}{
		{
			name: "valid",
			cfg: &Config{
				Server: ServerConfig{
					Endpoint: "localhost:9090",
					APIKey:   "test-key",
				},
			},
			wantErr: false,
		},
		{
			name: "missing endpoint",
			cfg: &Config{
				Server: ServerConfig{
					APIKey: "test-key",
				},
			},
			wantErr: true,
		},
		{
			name: "missing api_key",
			cfg: &Config{
				Server: ServerConfig{
					Endpoint: "localhost:9090",
				},
			},
			wantErr: true,
		},
		{
			name: "invalid profile",
			cfg: &Config{
				Server: ServerConfig{
					Endpoint: "localhost:9090",
					APIKey:   "test-key",
				},
				Profile: "invalid",
			},
			wantErr: true,
		},
		{
			name: "invalid process mode",
			cfg: &Config{
				Server: ServerConfig{
					Endpoint: "localhost:9090",
					APIKey:   "test-key",
				},
				Collectors: CollectorConfigs{
					Process: ProcessConfig{
						Mode: "invalid",
					},
				},
			},
			wantErr: true,
		},
		{
			name: "negative top_n",
			cfg: &Config{
				Server: ServerConfig{
					Endpoint: "localhost:9090",
					APIKey:   "test-key",
				},
				Collectors: CollectorConfigs{
					Process: ProcessConfig{
						TopN: -1,
					},
				},
			},
			wantErr: true,
		},
		{
			name: "unknown log parser",
			cfg: &Config{
				Server: ServerConfig{Endpoint: "localhost:9090", APIKey: "test-key"},
				Logs:   LogsConfig{Paths: []LogPath{{Path: "/var/log/x.log", Parser: "regex"}}},
			},
			wantErr: true,
		},
		{
			name: "known log parsers",
			cfg: &Config{
				Server: ServerConfig{Endpoint: "localhost:9090", APIKey: "test-key"},
				Logs: LogsConfig{Paths: []LogPath{
					{Path: "/a.log"}, {Path: "/b.log", Parser: "auto"}, {Path: "/c.log", Parser: "json"}, {Path: "/d.log", Parser: "cri"},
				}},
			},
			wantErr: false,
		},
		{
			name: "smart interval below 1s",
			cfg: &Config{
				Server:     ServerConfig{Endpoint: "localhost:9090", APIKey: "test-key"},
				Collectors: CollectorConfigs{Smart: CollectorConfig{Interval: 500 * time.Millisecond}},
			},
			wantErr: true,
		},
		{
			name: "plaintext to remote endpoint is rejected (fail-closed)",
			cfg: &Config{
				Server: ServerConfig{
					Endpoint: "ingest.example.com:9090",
					APIKey:   "test-key",
					TLS:      false,
				},
			},
			wantErr: true,
		},
		{
			name: "plaintext to remote allowed with explicit allow_insecure",
			cfg: &Config{
				Server: ServerConfig{
					Endpoint:      "ingest.example.com:9090",
					APIKey:        "test-key",
					TLS:           false,
					AllowInsecure: true,
				},
			},
			wantErr: false,
		},
		{
			name: "TLS to remote endpoint is fine",
			cfg: &Config{
				Server: ServerConfig{
					Endpoint: "ingest.example.com:9090",
					APIKey:   "test-key",
					TLS:      true,
				},
			},
			wantErr: false,
		},
		{
			name: "plaintext to loopback IP is allowed (dev)",
			cfg: &Config{
				Server: ServerConfig{
					Endpoint: "127.0.0.1:9090",
					APIKey:   "test-key",
				},
			},
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validate(tt.cfg)
			if (err != nil) != tt.wantErr {
				t.Errorf("validate() error = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}
}

// Each protection is its own switch with its own list, because they cover
// different things: command lines are collected on our initiative and carry a
// built-in word list, while journald fields exist because the operator's own
// code or runtime emits them, so nothing is masked until they say what.
func TestProtectionsAreIndependent(t *testing.T) {
	cfg := loadConfigFromYAML(t, "", "")
	if !cfg.Collectors.Process.ScrubEnabled() {
		t.Error("command-line scrubbing is off by default")
	}
	if cfg.Logs.Journald.CoredumpPayload {
		t.Error("the coredump payload ships by default")
	}
	if cfg.Logs.Journald.ScrubFields {
		t.Error("journald field scrubbing is on by default")
	}

	cfg = loadConfigFromYAML(t,
		"  journald:\n    coredump_payload: true\n    scrub_fields: true\n    custom_sensitive_patterns: [\"*_TOKEN\"]\n",
		"    scrub_args: false\n")
	if cfg.Collectors.Process.ScrubEnabled() {
		t.Error("scrub_args: false did not turn command-line scrubbing off")
	}
	if !cfg.Logs.Journald.CoredumpPayload {
		t.Error("coredump_payload: true did not take effect")
	}
	if !cfg.Logs.Journald.ScrubFields {
		t.Error("scrub_fields: true did not take effect")
	}
	if got := cfg.Logs.Journald.CustomSensitivePatterns; len(got) != 1 || got[0] != "*_TOKEN" {
		t.Errorf("CustomSensitivePatterns = %v, want the configured pattern", got)
	}
}

// A malformed glob would otherwise match nothing, quietly, for the life of the
// install — the operator asked for masking and would not get it.
func TestBadSensitivePatternFailsAtLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := "server:\n  endpoint: localhost:9090\n  api_key: test-key\n" +
		"logs:\n  journald:\n    scrub_fields: true\n    custom_sensitive_patterns: [\"[unclosed\"]\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("Load accepted a malformed glob")
	}
	if !strings.Contains(err.Error(), "[unclosed") {
		t.Errorf("error = %q, want it to name the pattern", err)
	}
}

// Either half configured without the other does nothing at all. Both are an
// intention that produces no effect, so both say so at startup.
func TestInertFieldScrubbingIsReported(t *testing.T) {
	cases := []struct {
		name     string
		journald string
		want     string
	}{
		{"switch on, no patterns", "  journald:\n    scrub_fields: true\n", "no patterns"},
		{"patterns without the switch", "  journald:\n    custom_sensitive_patterns: [\"*_TOKEN\"]\n", "scrub_fields"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			buf := &bytes.Buffer{}
			prev := log.Writer()
			log.SetOutput(buf)
			defer log.SetOutput(prev)

			loadConfigFromYAML(t, c.journald, "")

			if !strings.Contains(buf.String(), c.want) {
				t.Errorf("startup said %q, want a warning mentioning %q", buf.String(), c.want)
			}
		})
	}
}

// loadConfigFromYAML writes a minimal config carrying the given logs and
// process fragments, then loads it through the real Load path.
func loadConfigFromYAML(t *testing.T, logsExtra, processExtra string) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := "server:\n  endpoint: localhost:9090\n  api_key: test-key\n" +
		"collectors:\n  process:\n    enabled: true\n" + processExtra
	if logsExtra != "" {
		content += "logs:\n" + logsExtra
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return cfg
}

// A key the agent does not know is almost always a typo, and ignoring it means
// the operator configured something, saw no error, and gets none of it — the
// failure surfaces days later as "no data".
func TestUnknownKeyIsRejected(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "misspelled key",
			content: "server:\n  endpoint: localhost:9090\n  api-key: test-key\n",
			want:    "api-key",
		},
		{
			name:    "misspelled section",
			content: "server:\n  endpoint: localhost:9090\n  api_key: k\ncollectors:\n  prcoess:\n    enabled: true\n",
			want:    "prcoess",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(c.content), 0600); err != nil {
				t.Fatalf("write config: %v", err)
			}
			_, err := Load(path)
			if err == nil {
				t.Fatal("Load accepted an unknown key")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Errorf("error = %q, want it to name %q", err, c.want)
			}
		})
	}
}

// The keys we deprecated ourselves are a different case: the operator followed
// our older documentation. They load, and say what replaced them, rather than
// stopping an agent that was running yesterday.
func TestDeprecatedKeysWarnAndLoad(t *testing.T) {
	cases := []struct {
		name    string
		logs    string
		wantLog string
	}{
		{
			name:    "top-level service",
			logs:    "logs:\n  service: payments\n  service_namespace: shop\n",
			wantLog: "logs.service",
		},
		{
			name:    "per-path application",
			logs:    "logs:\n  paths:\n    - path: /var/log/app.log\n      application: payments\n",
			wantLog: "application",
		},
		{
			name:    "journald units as plain names",
			logs:    "logs:\n  journald:\n    enabled: true\n    units: [nginx, sshd]\n",
			wantLog: "units",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			buf := &bytes.Buffer{}
			prev := log.Writer()
			log.SetOutput(buf)
			defer log.SetOutput(prev)

			path := filepath.Join(t.TempDir(), "config.yaml")
			content := "server:\n  endpoint: localhost:9090\n  api_key: test-key\n" + c.logs
			if err := os.WriteFile(path, []byte(content), 0600); err != nil {
				t.Fatalf("write config: %v", err)
			}

			cfg, err := Load(path)
			if err != nil {
				t.Fatalf("a deprecated key stopped the agent: %v", err)
			}
			if !strings.Contains(buf.String(), c.wantLog) {
				t.Errorf("no warning naming %q, got:\n%s", c.wantLog, buf.String())
			}
			if c.name == "journald units as plain names" {
				if got := cfg.Logs.Journald.Units; len(got) != 2 || got[0].Name != "nginx" {
					t.Errorf("Units = %+v, want the two names carried over", got)
				}
			}
		})
	}
}

// The reference config ships on every host and is the file the installer
// copies. Strict parsing makes it a contract: if it drifts from the structs,
// every install breaks at once, so it is loaded here instead.
func TestShippedExampleConfigLoads(t *testing.T) {
	t.Setenv("HEXCOVERY_API_KEY", "hx_test")
	if _, err := Load("../../config.example.yaml"); err != nil {
		t.Fatalf("the shipped config.example.yaml does not load: %v", err)
	}
}

// The installed file must leave the choice of collectors to its profile:
// HEXCOVERY_PROFILE and an edited `profile:` would otherwise change nothing.
func TestShippedExampleConfigFollowsItsProfile(t *testing.T) {
	t.Setenv("HEXCOVERY_API_KEY", "hx_test")
	t.Setenv("HEXCOVERY_PROFILE", "eks")
	cfg, err := Load("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if c := cfg.Collectors; c.Host.IsEnabled() || c.Process.IsEnabled() || !c.Kubernetes.IsEnabled() {
		t.Errorf("host=%v process=%v kubernetes=%v, want the eks profile's false, false, true",
			c.Host.IsEnabled(), c.Process.IsEnabled(), c.Kubernetes.IsEnabled())
	}
}

func TestLoadWarnsWhenNothingIsCollected(t *testing.T) {
	const server = "server:\n  endpoint: localhost:9090\n  api_key: test-key\n"
	tests := []struct {
		name, body string
		want       bool
	}{
		{"no profile and no collector", server, true},
		{"a profile", server + "profile: linux\n", false},
		{"one collector", server + "collectors:\n  raid:\n    enabled: true\n", false},
		{"only a log file", server + "logs:\n  paths:\n    - path: /var/log/app.log\n", false},
		{"only a journald unit", server + "logs:\n  journald:\n    units:\n      - name: nginx\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfigFile(t, tt.body, 0o600)
			out := captureLog(t, func() {
				if _, err := Load(path); err != nil {
					t.Fatal(err)
				}
			})
			if got := strings.Contains(out, "nothing to collect"); got != tt.want {
				t.Errorf("warned = %v, want %v; log: %q", got, tt.want, out)
			}
		})
	}
}

// logs.enabled never existed in LogsConfig, but every official chart release
// so far renders it into the cluster-agent ConfigMap. An agent carrying strict
// parsing must still start against a chart that has not been upgraded with it.
func TestReleasedChartKeyStillLoads(t *testing.T) {
	buf := &bytes.Buffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	defer log.SetOutput(prev)

	path := filepath.Join(t.TempDir(), "config.yaml")
	content := "server:\n  endpoint: localhost:9090\n  api_key: test-key\nlogs:\n  enabled: false\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	if _, err := Load(path); err != nil {
		t.Fatalf("a key the released chart renders stopped the agent: %v", err)
	}
	if !strings.Contains(buf.String(), "logs.enabled") {
		t.Errorf("no warning naming logs.enabled, got:\n%s", buf.String())
	}
}

// The custom unmarshaler on JournaldUnit must not become the one place where a
// typo is still accepted: yaml.v3 does not carry KnownFields into Node.Decode,
// so the strictness has to be written by hand.
func TestUnknownKeyInsideAJournaldUnitIsRejected(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	content := "server:\n  endpoint: localhost:9090\n  api_key: test-key\n" +
		"logs:\n  journald:\n    enabled: true\n    units:\n      - name: nginx\n        servce: web\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatalf("write config: %v", err)
	}

	_, err := Load(path)
	if err == nil {
		t.Fatal("a misspelled key inside a journald unit was accepted")
	}
	if !strings.Contains(err.Error(), "servce") {
		t.Errorf("error = %q, want it to name the key", err)
	}
}
