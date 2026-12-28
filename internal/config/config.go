package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Config is the agent configuration structure.
type Config struct {
	Server     ServerConfig     `yaml:"server"`
	Profile    string           `yaml:"profile"`
	Interval   time.Duration    `yaml:"interval"`
	Collectors CollectorConfigs `yaml:"collectors"`
	Logs       LogsConfig       `yaml:"logs"`
	// HostRoot is where the host's /proc and /sys are mounted when the agent
	// runs in a container (the DaemonSet mounts them under /host). Empty = the
	// agent's own /proc and /sys, which on a host are the host's.
	// Env: HEXCOVERY_HOST_ROOT.
	HostRoot string `yaml:"host_root"`
}

// ServerConfig specifies the ingest server endpoint and authentication.
type ServerConfig struct {
	Endpoint string `yaml:"endpoint"`
	//#nosec G117 -- APIKey is a config field, not a hardcoded secret
	APIKey string `yaml:"api_key"`
	TLS    bool   `yaml:"tls"`
	// AllowInsecure is an explicit opt-in to ship the API key over a
	// plaintext (non-TLS) connection to a non-loopback endpoint. Without
	// it, such a config is rejected at startup (fail-closed) rather than
	// silently leaking the key on the wire. Loopback endpoints are
	// always allowed plaintext for local development.
	AllowInsecure bool `yaml:"allow_insecure"`
}

// CollectorConfigs holds per-collector configuration.
type CollectorConfigs struct {
	Host       CollectorConfig  `yaml:"host"`
	Disk       CollectorConfig  `yaml:"disk"`
	Filesystem CollectorConfig  `yaml:"filesystem"`
	Network    CollectorConfig  `yaml:"network"`
	Process    ProcessConfig    `yaml:"process"`
	Kubernetes KubernetesConfig `yaml:"kubernetes"`
	// Disk-health collectors. OFF by default (bare-metal only): SMART shells out
	// to smartctl and needs CAP_SYS_RAWIO/CAP_SYS_ADMIN; RAID reads /proc/mdstat
	// (no privilege). Enable explicitly per host that has the hardware.
	Smart CollectorConfig `yaml:"smart"`
	Raid  CollectorConfig `yaml:"raid"`
}

// CollectorConfig is the base configuration for a collector.
type CollectorConfig struct {
	// Enabled decides whether the collector runs. It is a pointer because the
	// absence of the key has to be distinguishable from `enabled: false`: nil
	// leaves the decision to the profile, a written value wins either way.
	// Read it through IsEnabled.
	Enabled  *bool         `yaml:"enabled"`
	Interval time.Duration `yaml:"interval"`
}

// IsEnabled reports whether the collector runs. Call it after Load: profile
// defaults fill in what the operator left unwritten.
func (c CollectorConfig) IsEnabled() bool { return c.Enabled != nil && *c.Enabled }

func boolPtr(b bool) *bool { return &b }

// ProcessConfig extends CollectorConfig with process-specific options.
type ProcessConfig struct {
	CollectorConfig `yaml:",inline"`
	Mode            string `yaml:"mode"` // "top" or "all"
	TopN            int    `yaml:"top_n"`
	// ScrubArgs hides the value of command-line arguments whose name looks
	// like a secret (password, token, api_key, …) before the cmdline leaves
	// the host. nil = true. CustomSensitiveWords extends the built-in list.
	ScrubArgs            *bool    `yaml:"scrub_args"`
	CustomSensitiveWords []string `yaml:"custom_sensitive_words"`
}

// ScrubEnabled reports whether command-line secrets are masked (nil → true).
func (p *ProcessConfig) ScrubEnabled() bool { return defaultTrue(p.ScrubArgs) }

// K8s collection roles. See KubernetesConfig.Role.
const (
	K8sRoleNode    = "node"    // DaemonSet: node-local collection + container-log enricher
	K8sRoleCluster = "cluster" // single leader-elected cluster agent: owns the K8s API watches
)

// KubernetesConfig extends CollectorConfig with K8s-specific options.
type KubernetesConfig struct {
	CollectorConfig `yaml:",inline"`
	ClusterName     string `yaml:"cluster_name"`
	Namespace       string `yaml:"namespace"`
	// Role selects how K8s collection runs: "node" (default — the DaemonSet, node-local
	// only) or "cluster" (the single leader-elected cluster agent that owns the K8s API
	// informers/watches, so cluster-wide objects aren't collected once per node and pod
	// DELETEs are observed for an authoritative terminal signal). Env: HEXCOVERY_K8S_ROLE.
	Role     string            `yaml:"role"`
	Metadata K8sMetadataConfig `yaml:"metadata"`
	Kubelet  K8sKubeletConfig  `yaml:"kubelet"`
}

// IsHostInstall reports whether the agent runs on a host as its system agent —
// the host collector on, outside a container. Under a host root (the DaemonSet)
// the host collector reads the node, but the host's log files and journal are
// not there: the host-install log defaults do not apply.
func (cfg *Config) IsHostInstall() bool {
	return cfg.Collectors.Host.IsEnabled() && cfg.HostRoot == ""
}

// IsClusterRole reports whether K8s collection runs as the cluster agent.
func (k *KubernetesConfig) IsClusterRole() bool { return k.Role == K8sRoleCluster }

// DefaultKubeletPort is the kubelet's authenticated HTTPS port.
const DefaultKubeletPort = 10250

// K8sKubeletConfig is how the node role reaches its own node's kubelet.
type K8sKubeletConfig struct {
	// TLSVerify checks the kubelet's serving certificate against the cluster CA.
	// nil = true. Managed clusters whose kubelets serve self-signed certificates
	// (their own metrics-server runs with --kubelet-insecure-tls) need false.
	TLSVerify *bool `yaml:"tls_verify"`
	Port      int   `yaml:"port"`
}

// VerifyTLS reports whether the kubelet's certificate is verified (nil → true).
func (k K8sKubeletConfig) VerifyTLS() bool { return defaultTrue(k.TLSVerify) }

// PortOrDefault is the configured kubelet port, DefaultKubeletPort when unset.
func (k K8sKubeletConfig) PortOrDefault() int {
	if k.Port == 0 {
		return DefaultKubeletPort
	}
	return k.Port
}

// K8sMetadataConfig is the object label/annotation collection allowlist. Each field is
// empty by default → the built-in generous defaults apply (DefaultMetadataConfig); a
// non-empty field REPLACES that default. An allowlist entry ending in "/" is a domain
// prefix (keeps every key under it), otherwise an exact key.
type K8sMetadataConfig struct {
	LabelAllow      []string `yaml:"label_allow"`
	AnnotationAllow []string `yaml:"annotation_allow"`
	ValueMaxBytes   int      `yaml:"value_max_bytes"`
}

// LogsConfig specifies log collection settings.
//
// Log identity is per path and per unit only: each LogPath / JournaldUnit
// carries its own Service / Project and there is no global fallback (one
// would attribute every system log on a host, /var/log/fail2ban.log
// included, to whatever app runs there). Paths and units without attribution
// land unattributed and stay out of the Projects page. The keys this replaced
// are declared below so they warn instead of failing the strict load.
type LogsConfig struct {
	Paths    []LogPath      `yaml:"paths"`
	Journald JournaldConfig `yaml:"journald"`

	// System-log defaults — independent, additive, default-ON toggles (the binary
	// holds the default; config.example documents them as commented defaults).
	// SystemDefaults: tail the common /var/log files. ServiceDefaults: auto-detect
	// known-service logs (nginx/postgres/…). Both unattributed. Setting one to false
	// disables only that group; explicit logs.paths still apply (and override the
	// specific file). nil = default true.
	SystemDefaults  *bool `yaml:"system_defaults"`
	ServiceDefaults *bool `yaml:"service_defaults"`

	// Without effect, and declared only so strict parsing reports them as
	// deprecated rather than as a typo. A global identity would attribute
	// every system log on the host — /var/log/fail2ban.log included — to
	// whatever application runs there, so attribution is per path and per unit.
	DeprecatedService          string `yaml:"service"`
	DeprecatedServiceNamespace string `yaml:"service_namespace"`

	// Without effect: Helm charts up to 0.9.0 render it into the cluster agent's
	// ConfigMap, and an agent must start against a chart older than itself.
	DeprecatedEnabled *bool `yaml:"enabled"`
}

// CollectSystemFiles reports whether the common /var/log system files are tailed
// by default (nil → true). Pointer receiver: LogsConfig is large (avoids copying).
func (lc *LogsConfig) CollectSystemFiles() bool { return defaultTrue(lc.SystemDefaults) }

// CollectServiceLogs reports whether known-service log auto-detect runs (nil → true).
func (lc *LogsConfig) CollectServiceLogs() bool { return defaultTrue(lc.ServiceDefaults) }

// defaultTrue reads a *bool config toggle whose unset value means on.
func defaultTrue(p *bool) bool {
	return p == nil || *p
}

// LogPath is a single log file configuration.
//
// `Project` matches the dashboard's UX vocabulary (the Projects page
// lists distinct values of it) — internally it still maps to the OTel
// `service.namespace` attribute on the wire (see
// cmd/agent/main.go:buildLogPathConfigs which translates Project
// → logs.PathConfig.ServiceNamespace).
type LogPath struct {
	Path   string            `yaml:"path"`
	Labels map[string]string `yaml:"labels"`
	Parser string            `yaml:"parser"` // "auto" (default), "json", "cri"
	// Per-path service identity. Maps to the OTel `service.name`
	// attribute on the wire and the `service` column.
	Service string `yaml:"service"`
	// Per-path project grouping. Maps to the OTel
	// `service.namespace` attribute on the wire and the
	// `service_namespace` column. Drives the dashboard's
	// Projects page (one row per distinct value).
	Project string `yaml:"project"`

	// The older spellings of Service and Project, declared so strict parsing
	// can tell them apart from a typo.
	DeprecatedApplication      string `yaml:"application"`
	DeprecatedServiceNamespace string `yaml:"service_namespace"`
}

// JournaldUnit is one systemd unit the agent should tail through
// journalctl. `Name` is what `--unit=` gets fed (with or without the
// `.service` suffix — the agent normalises both forms). `Service` and
// `Project` are the same per-path attribution model used by
// LogPath: per-unit only, no global fallback. A unit listed without
// either filled stays tailed, but its lines belong to no Project.
//
// Vocabulary mapping is the same as LogPath:
//
//	Service → OTel service.name      → OQL `service`
//	Project → OTel service.namespace → OQL `service_namespace`
type JournaldUnit struct {
	Name    string `yaml:"name"`
	Service string `yaml:"service"`
	Project string `yaml:"project"`
}

// UnmarshalYAML also accepts a unit's bare name, the shape this list had
// before per-unit attribution existed (`units: [nginx, sshd]`). Strict parsing
// would otherwise stop an agent whose config predates that change over a form
// that still says everything it needs to.
func (j *JournaldUnit) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		var name string
		if err := value.Decode(&name); err != nil {
			return err
		}
		slog.Warn("a journald unit written as a plain name is deprecated; write `- name: <unit>` and add service:/project: to attribute it",
			"unit", name, "key", "logs.journald.units")
		j.Name = name
		return nil
	}
	// Node.Decode does not carry the decoder's KnownFields, so without this
	// the one struct with a custom unmarshaler would be the one place where a
	// misspelled key is still accepted in silence.
	if value.Kind == yaml.MappingNode {
		for i := 0; i < len(value.Content)-1; i += 2 {
			switch value.Content[i].Value {
			case "name", "service", "project":
			default:
				return fmt.Errorf("line %d: field %s not found in a logs.journald.units entry (known: name, service, project)",
					value.Content[i].Line, value.Content[i].Value)
			}
		}
	}

	// An alias without the method, or Decode would recurse into this function.
	type journaldUnitFields JournaldUnit
	var u journaldUnitFields
	if err := value.Decode(&u); err != nil {
		return err
	}
	*j = JournaldUnit(u)
	return nil
}

// JournaldConfig specifies journald collection settings.
type JournaldConfig struct {
	// Enabled false turns journald off whatever else is set here. nil = on for a
	// host install that collects all units, and wherever Units are listed.
	Enabled *bool          `yaml:"enabled"`
	Units   []JournaldUnit `yaml:"units"`

	// AllUnits (default true) collects EVERY journald unit, unattributed. When on,
	// listing Units no longer *filters* — it attributes the listed units over the
	// all-units stream. Set false to filter to only the listed Units. nil = true.
	AllUnits *bool `yaml:"all_units"`

	// CoredumpPayload ships what systemd-coredump attaches to a crash entry:
	// the dead process's whole environment (COREDUMP_ENVIRON), its raw command
	// line, its memory map. Off by default — nobody asks for that, systemd
	// attaches it on its own — leaving the diagnosis: which unit, which
	// binary, which signal. On for a staging host where a full dump is worth
	// more than the risk.
	CoredumpPayload bool `yaml:"coredump_payload"`

	// ScrubFields masks the structured fields whose name matches
	// CustomSensitivePatterns. Unlike command-line scrubbing there is no
	// built-in list: a structured field exists because this operator's code or
	// runtime emits it (Docker's journald driver copies container environment
	// variables in with --log-opt env=), so what counts as a secret is theirs
	// to name.
	ScrubFields bool `yaml:"scrub_fields"`

	// CustomSensitivePatterns are globs over field names (path.Match,
	// case-insensitive): "*PASSWORD*", "ACME_*_KEY". Globs, not substrings —
	// the command-line list matches substrings, this one does not.
	CustomSensitivePatterns []string `yaml:"custom_sensitive_patterns"`
}

// CollectAllUnits reports whether all journald units are collected (nil → true).
func (j JournaldConfig) CollectAllUnits() bool { return defaultTrue(j.AllUnits) }

// ShouldStart reports whether the journald tailer should run at all. Unless
// Enabled says so (applyLogDefaults sets it for host profiles), it runs only when
// specific units are listed — NOT merely because all_units defaults on. So a
// K8s-only agent (Host disabled → applyLogDefaults skipped, no units) never attempts
// journald, which would fail in a container with no journalctl.
func (j JournaldConfig) ShouldStart() bool {
	if j.Enabled != nil {
		return *j.Enabled
	}
	return len(j.Units) > 0
}

// Load reads a config file from the given path, applies environment variable
// overrides, and applies profile defaults. Warns if the file holds the API key
// and is world-readable.
func Load(configPath string) (*Config, error) {
	data, err := os.ReadFile(configPath) //#nosec G304 -- config file path from CLI args
	if err != nil {
		// A missing file has two very different causes and the remedy differs:
		// on a host it means the installer never ran (copying the binary by
		// hand is not an install), in Kubernetes it means the ConfigMap is not
		// mounted where the chart says.
		if errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("no config file at %s: on a host, run the installer "+
				"(https://get.hexcovery.com/agent) or pass -config <path>; in Kubernetes, "+
				"check the agent ConfigMap is mounted", configPath)
		}
		return nil, fmt.Errorf("read config file: %w", err)
	}

	// Strict: a key the agent does not know is almost always a typo, and
	// accepting it silently means the operator configured something, saw no
	// error, and got none of it — a failure that surfaces days later as "no
	// data". The keys we deprecated ourselves are declared below and warn
	// instead, since there the operator followed our own older documentation.
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		// Not "see config.example.yaml": the installer writes that file AS the
		// config, so on an installed host there is no copy of it to consult,
		// and in Kubernetes there is no file at all.
		return nil, fmt.Errorf("parse config %s: %w\n(every key the agent understands: %s)",
			configPath, err, "https://docs.hexcovery.com/data-collection/agent-configuration/")
	}
	warnDeprecatedKeys(&cfg)

	// Warn when the file is world-readable AND holds the API key. In K8s the
	// config is a mounted ConfigMap (0644) and the key comes from the
	// HEXCOVERY_API_KEY env (a Secret), so there is nothing to protect. Group
	// access is expected: the installer lays the file out as
	// root:hexcovery-agent 0640 so the daemon can read but never write it.
	if cfg.Server.APIKey != "" {
		if info, statErr := os.Stat(configPath); statErr == nil {
			if mode := info.Mode().Perm(); mode&0o007 != 0 {
				slog.Warn("config file is world-readable and contains the API key; recommend chown root:hexcovery-agent + chmod 0640",
					"path", configPath, "mode", fmt.Sprintf("%o", mode))
			}
		}
	}

	if err := applyEnvOverrides(&cfg); err != nil {
		return nil, fmt.Errorf("environment override: %w", err)
	}

	warnInertFieldScrubbing(cfg.Logs.Journald)

	// Apply profile defaults
	if err := applyProfileDefaults(&cfg); err != nil {
		return nil, fmt.Errorf("apply profile defaults: %w", err)
	}

	// Validate
	if err := validate(&cfg); err != nil {
		return nil, fmt.Errorf("validate config: %w", err)
	}
	if cfg.HostRoot != "" && cfg.Collectors.Filesystem.IsEnabled() {
		slog.Warn("collectors.filesystem has no effect with host_root: the mounts seen from a container are its own")
	}
	if !cfg.collectsAnything() {
		slog.Warn("nothing to collect: no profile, collector or log is configured; "+
			"on a host set `profile: linux` (or HEXCOVERY_PROFILE=linux)", "path", configPath)
	}

	return &cfg, nil
}

func (cfg *Config) collectsAnything() bool {
	c := &cfg.Collectors
	return c.Host.IsEnabled() || c.Disk.IsEnabled() || c.Filesystem.IsEnabled() || c.Network.IsEnabled() ||
		c.Process.IsEnabled() || c.Kubernetes.IsEnabled() || c.Smart.IsEnabled() || c.Raid.IsEnabled() ||
		len(cfg.Logs.Paths) > 0 || cfg.Logs.Journald.ShouldStart()
}

// warnDeprecatedKeys reports the keys the agent still parses but no longer
// acts on, naming what replaced them. They are declared in the structs so
// strict parsing can tell "we renamed this" apart from "you mistyped this".
func warnDeprecatedKeys(cfg *Config) {
	if cfg.Logs.DeprecatedService != "" || cfg.Logs.DeprecatedServiceNamespace != "" {
		slog.Warn("logs.service and logs.service_namespace have no effect: attribution is per entry, "+
			"so set service:/project: on each logs.paths and logs.journald.units entry instead",
			"logs.service", cfg.Logs.DeprecatedService, "logs.service_namespace", cfg.Logs.DeprecatedServiceNamespace)
	}
	if cfg.Logs.DeprecatedEnabled != nil {
		slog.Warn("logs.enabled has no effect and never had one: what a workload collects follows from its role "+
			"and from the logs.paths / logs.journald it is given",
			"key", "logs.enabled")
	}
	for _, p := range cfg.Logs.Paths {
		if p.DeprecatedApplication != "" || p.DeprecatedServiceNamespace != "" {
			slog.Warn("a log path still uses application:/service_namespace:, which have no effect; "+
				"they are now service: and project:",
				"path", p.Path, "application", p.DeprecatedApplication, "service_namespace", p.DeprecatedServiceNamespace)
		}
	}
}

// warnInertFieldScrubbing reports a journald field policy that cannot do
// anything: half of it configured is an intention with no effect, and silence
// would leave the operator wondering why nothing is masked.
func warnInertFieldScrubbing(j JournaldConfig) {
	switch {
	case j.ScrubFields && len(j.CustomSensitivePatterns) == 0:
		slog.Warn("logs.journald.scrub_fields is on with no patterns: nothing will be masked; list the field names in custom_sensitive_patterns")
	case !j.ScrubFields && len(j.CustomSensitivePatterns) > 0:
		slog.Warn("logs.journald.custom_sensitive_patterns are configured but scrub_fields is off: no field will be masked")
	}
}

// applyEnvOverrides applies environment variable overrides with HEXCOVERY_ prefix.
// A value the agent cannot parse is an error naming the variable: an operator
// who set it expects it to be in effect.
func applyEnvOverrides(cfg *Config) error {
	if v := os.Getenv("HEXCOVERY_API_KEY"); v != "" {
		cfg.Server.APIKey = v
	}
	if v := os.Getenv("HEXCOVERY_SERVER_ENDPOINT"); v != "" {
		cfg.Server.Endpoint = v
	}
	if v := os.Getenv("HEXCOVERY_SERVER_TLS"); v != "" {
		tls, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("HEXCOVERY_SERVER_TLS=%q is not a boolean: use true or false", v)
		}
		cfg.Server.TLS = tls
	}
	if v := os.Getenv("HEXCOVERY_PROFILE"); v != "" {
		cfg.Profile = v
	}
	if v := os.Getenv("HEXCOVERY_INTERVAL"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("HEXCOVERY_INTERVAL=%q is not a duration: use a value like 10s or 1m", v)
		}
		cfg.Interval = d
	}
	if v := os.Getenv("HEXCOVERY_CLUSTER_NAME"); v != "" {
		cfg.Collectors.Kubernetes.ClusterName = v
	}
	if v := os.Getenv("HEXCOVERY_K8S_ROLE"); v != "" {
		cfg.Collectors.Kubernetes.Role = v
	}
	if v := os.Getenv("HEXCOVERY_HOST_ROOT"); v != "" {
		cfg.HostRoot = v
	}
	// Log attribution is per path / per unit only; these env vars name a
	// global fallback the agent does not have. The warning is the operator's
	// only signal that the attribution has to move into the config.
	if os.Getenv("HEXCOVERY_SERVICE") != "" {
		slog.Warn("HEXCOVERY_SERVICE has no effect; " +
			"set 'service:' on each entry under logs.paths or logs.journald.units instead (see config.example.yaml)")
	}
	if os.Getenv("HEXCOVERY_SERVICE_NAMESPACE") != "" {
		slog.Warn("HEXCOVERY_SERVICE_NAMESPACE has no effect; " +
			"set 'project:' on each entry under logs.paths or logs.journald.units instead (see config.example.yaml)")
	}
	return nil
}

// validate checks that required fields are set and values are within acceptable ranges.
func validate(cfg *Config) error {
	if err := validateServer(&cfg.Server); err != nil {
		return err
	}
	if cfg.Profile != "" && !isValidProfile(cfg.Profile) {
		return unknownProfileError(cfg.Profile)
	}
	if err := validateIntervals(cfg); err != nil {
		return err
	}
	if m := cfg.Collectors.Process.Mode; m != "" && m != "top" && m != "all" {
		return fmt.Errorf("process.mode must be 'top' or 'all'")
	}
	if cfg.Collectors.Process.TopN < 0 {
		return fmt.Errorf("process.top_n must be >= 0")
	}
	if p := cfg.Collectors.Kubernetes.Kubelet.Port; p < 0 || p > 65535 {
		return fmt.Errorf("collectors.kubernetes.kubelet.port %d is not a TCP port: use 1-65535, or leave it unset for %d",
			p, DefaultKubeletPort)
	}
	if r := cfg.HostRoot; r != "" && !path.IsAbs(r) {
		return fmt.Errorf("host_root %q must be an absolute path, like /host", r)
	}
	// A malformed glob would match nothing, quietly, for the life of the
	// install — and the operator asked for masking.
	for _, p := range cfg.Logs.Journald.CustomSensitivePatterns {
		if _, err := path.Match(p, ""); err != nil {
			return fmt.Errorf("logs.journald.custom_sensitive_patterns: %q is not a valid glob: %w", p, err)
		}
	}
	return validateLogPaths(cfg.Logs.Paths)
}

func validateServer(s *ServerConfig) error {
	if s.Endpoint == "" {
		return fmt.Errorf("server.endpoint is required (set it in the config or as HEXCOVERY_SERVER_ENDPOINT; " +
			"your organization's endpoint is shown in the dashboard)")
	}
	if s.APIKey == "" {
		return fmt.Errorf("server.api_key is required (set HEXCOVERY_API_KEY environment variable)")
	}
	// Fail closed on plaintext to a remote endpoint: the API key travels in
	// gRPC metadata, so a non-TLS dial to anything but loopback would leak it.
	// Operators must consciously choose `tls: true` (recommended) or
	// `allow_insecure: true`.
	if !s.TLS && !s.AllowInsecure && !isLoopbackEndpoint(s.Endpoint) {
		return fmt.Errorf("refusing to send the API key over a plaintext connection to %q: "+
			"set 'tls: true' (recommended) or 'allow_insecure: true' to override", s.Endpoint)
	}
	return nil
}

// validateIntervals requires every interval to be unset or at least 1s.
func validateIntervals(cfg *Config) error {
	if cfg.Interval != 0 && cfg.Interval < time.Second {
		return fmt.Errorf("global interval must be >= 1s")
	}
	intervals := []struct {
		name string
		val  time.Duration
	}{
		{"collectors.host.interval", cfg.Collectors.Host.Interval},
		{"collectors.disk.interval", cfg.Collectors.Disk.Interval},
		{"collectors.filesystem.interval", cfg.Collectors.Filesystem.Interval},
		{"collectors.network.interval", cfg.Collectors.Network.Interval},
		{"collectors.process.interval", cfg.Collectors.Process.Interval},
		{"collectors.kubernetes.interval", cfg.Collectors.Kubernetes.Interval},
		{"collectors.smart.interval", cfg.Collectors.Smart.Interval},
		{"collectors.raid.interval", cfg.Collectors.Raid.Interval},
	}
	for _, iv := range intervals {
		if iv.val != 0 && iv.val < time.Second {
			return fmt.Errorf("%s must be >= 1s", iv.name)
		}
	}
	return nil
}

func validateLogPaths(paths []LogPath) error {
	for i, p := range paths {
		if p.Path == "" {
			return fmt.Errorf("logs.paths[%d].path must not be empty", i)
		}
		switch p.Parser {
		case "", "auto", "json", "cri":
		default:
			return fmt.Errorf("logs.paths[%d].parser %q is not supported: use auto, json or cri", i, p.Parser)
		}
	}
	return nil
}

// isLoopbackEndpoint reports whether the endpoint's host is a loopback
// address (localhost / 127.0.0.0-8 / ::1). Plaintext is tolerated there for
// local dev. An unparseable or hostname-based endpoint is treated as
// non-loopback (fail safe — assume remote).
func isLoopbackEndpoint(endpoint string) bool {
	host, _, err := net.SplitHostPort(endpoint)
	if err != nil {
		host = endpoint // no port — treat the whole string as the host
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

// ResolveInterval resolves the effective interval for a collector.
// Resolution order: collector-specific > global > built-in default (10s)
func (cfg *Config) ResolveInterval(collectorInterval time.Duration) time.Duration {
	if collectorInterval != 0 {
		return collectorInterval
	}
	if cfg.Interval != 0 {
		return cfg.Interval
	}
	return 10 * time.Second // built-in default
}
