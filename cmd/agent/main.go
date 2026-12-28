package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/collector/disk"
	"github.com/hexcovery/agent/internal/collector/filesystem"
	"github.com/hexcovery/agent/internal/collector/host"
	"github.com/hexcovery/agent/internal/collector/k8s"
	"github.com/hexcovery/agent/internal/collector/logs"
	"github.com/hexcovery/agent/internal/collector/network"
	"github.com/hexcovery/agent/internal/collector/process"
	"github.com/hexcovery/agent/internal/collector/raid"
	"github.com/hexcovery/agent/internal/collector/sensors"
	"github.com/hexcovery/agent/internal/collector/smart"
	"github.com/hexcovery/agent/internal/collector/systemd"
	"github.com/hexcovery/agent/internal/config"
	"github.com/hexcovery/agent/internal/exporter"
	"github.com/hexcovery/agent/internal/identity"
	"github.com/hexcovery/agent/internal/lifecycle"
	"github.com/hexcovery/agent/internal/memlimit"
)

// Version is set at build time via ldflags.
var Version = "dev"

// stopFunc is a cleanup function called on shutdown.
type stopFunc func()

func main() {
	configPath := flag.String("config", "/etc/hexcovery-agent/config.yaml", "Path to config file")
	showVersion := flag.Bool("version", false, "print version and exit")
	flag.Usage = usage
	flag.Parse()

	// `version` without a dash is what people try first, and Go's flag package
	// stops at the first non-flag argument and ignores the rest — left to it,
	// that would start a second agent on a host that already runs one,
	// reporting under the same host id. Anything else positional is a typo and
	// says so rather than being swallowed.
	switch args := flag.Args(); {
	case len(args) == 1 && args[0] == "version":
		*showVersion = true
	case len(args) > 0:
		fmt.Fprintf(os.Stderr, "unknown argument %q\n\n", args[0])
		usage()
		os.Exit(2)
	}

	if *showVersion {
		fmt.Println(Version)
		return
	}
	slog.Info("Hexcovery Agent starting", "version", Version)
	memlimit.Apply()

	cfg, err := config.Load(*configPath)
	if err != nil {
		fatal("failed to load config", err)
	}

	exp, err := exporter.New(&exporter.Config{
		Endpoint: cfg.Server.Endpoint,
		APIKey:   cfg.Server.APIKey,
		TLS:      cfg.Server.TLS,
	})
	if err != nil {
		fatal("failed to create exporter", err)
	}

	registry := collector.NewRegistry()
	var cleanups []stopFunc
	host.SetVersion(Version)

	var hostID uuid.UUID
	var hostname string
	if cfg.Collectors.Kubernetes.IsEnabled() && cfg.Collectors.Kubernetes.IsClusterRole() {
		// Cluster agent: only the single leader-elected cluster-scoped K8s
		// collection — nothing node-local (no host identity, no host metrics/logs).
		cleanups = append(cleanups, startClusterAgent(cfg, exp)...)
	} else {
		k8sClient, clusterID := nodeCluster(cfg)
		hostID, hostname = hostIdentity(clusterID)
		registerSystemCollectors(cfg, registry, exp, hostID, hostname)
		k8sCleanups, logEnricher := registerK8sCollectors(cfg, registry, exp, k8sClient, clusterID)
		cleanups = append(cleanups, k8sCleanups...)
		cleanups = append(cleanups, registerLogCollectors(cfg, exp, hostID, hostname, logEnricher)...)
		registry.Start()
		cleanups = append(cleanups, serveNodeHealth(exp, registry.Len()))
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	slog.Info("agent started")

	// A key the server has rejected cannot be waited out: everything collected
	// from here is thrown away at the first export. Stopping turns a process
	// that looks healthy and ships nothing into a failed unit that says why,
	// and systemd's restart brings it back the moment the key is fixed.
	exitCode := 0
	select {
	case <-sigCh:
		slog.Info("shutdown signal received")
		if cfg.IsHostInstall() && !cfg.Collectors.Kubernetes.IsClusterRole() {
			tellShutdown(exp, hostID, hostname)
		}
	case <-exp.Rejected():
		slog.Error("stopping: the server rejected the API key, so nothing collected here can be delivered")
		exitCode = 1
	}

	// A second signal during graceful shutdown forces an immediate exit.
	// Otherwise a stuck Stop method would require SIGKILL from the operator.
	go func() {
		<-sigCh
		slog.Warn("second shutdown signal received, forcing exit")
		os.Exit(1)
	}()

	registry.Stop()
	for _, fn := range cleanups {
		fn()
	}
	exp.Stop()

	slog.Info("agent stopped")
	if exitCode != 0 {
		os.Exit(exitCode)
	}
}

// shutdownReportTimeout bounds how long a stopping agent waits to tell the
// server its host is rebooting or powering off.
const shutdownReportTimeout = 3 * time.Second

// tellShutdown tells the server about a reboot or poweroff in progress, before
// the collectors stop: systemd is still answering and the network is still up
// (the unit is ordered after network-online.target and dbus.service).
func tellShutdown(exp *exporter.Exporter, hostID uuid.UUID, hostname string) {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownReportTimeout)
	defer cancel()
	event, err := lifecycle.Report(ctx, exp.SendLifecycle, hostID, hostname)
	switch {
	case event == "":
	case err != nil:
		slog.Warn("could not tell the server about the shutdown in progress; it will read as the host going silent",
			"event", event, "err", err)
	default:
		slog.Info("shutdown in progress, told the server", "event", event)
	}
}

// fatal logs an unrecoverable startup error and exits.
func fatal(msg string, err error) {
	slog.Error(msg, "err", err)
	os.Exit(1)
}

// needsCluster reports whether a node-local agent must reach the Kubernetes API:
// to collect from it, or only to learn the cluster its node's identity includes.
func needsCluster(cfg *config.Config) bool {
	return cfg.Collectors.Kubernetes.IsEnabled() || os.Getenv("NODE_NAME") != ""
}

// nodeCluster is the cluster a node-local agent runs in, nil and the zero id on a
// plain host.
func nodeCluster(cfg *config.Config) (*k8s.Client, uuid.UUID) {
	if !needsCluster(cfg) {
		return nil, uuid.Nil
	}
	return newK8sClient(cfg)
}

// hostIdentity derives the node-local host id + name. In Kubernetes the cluster
// and the downward-API NODE_NAME give a stable per-node id (no machine-id, no
// /var/lib to persist to), so the host doesn't churn a random UUID on pod restart
// and no host-id warnings fire; on a Linux host we derive/persist from machine-id.
// Only the node role calls this — the cluster agent has no host identity.
func hostIdentity(clusterID uuid.UUID) (uuid.UUID, string) {
	if node := os.Getenv("NODE_NAME"); node != "" {
		return identity.NodeID(clusterID, node), node
	}
	hostID := identity.HostID(stateDirectory())
	hostname, err := os.Hostname()
	if err != nil {
		// Rare (broken /etc/hostname or syscall error). Don't refuse to start —
		// the host_id UUID is canonical; the host string is just a label.
		slog.Warn("failed to read the hostname, using \"unknown\"", "err", err)
		hostname = "unknown"
	}
	return hostID, hostname
}

// stateDirectory is where the agent keeps the few facts that must survive a
// restart (host id, journald cursor). systemd sets STATE_DIRECTORY for our
// unit; the conventional path covers non-systemd runs.
func stateDirectory() string {
	if dir := os.Getenv("STATE_DIRECTORY"); dir != "" {
		return dir
	}
	return "/var/lib/hexcovery-agent"
}

type systemCollectorDef struct {
	name     string
	enabled  bool
	interval time.Duration
	create   func() (collector.Collector, error)
}

// registerSystemCollectors registers host, disk, filesystem, network, and process collectors.
func registerSystemCollectors(cfg *config.Config, registry *collector.Registry, sink collector.Sink, hostID uuid.UUID, hostname string) {
	for _, d := range systemCollectorDefs(cfg, sink, hostID, hostname) {
		if !d.enabled {
			continue
		}
		c, err := d.create()
		if err != nil {
			fatal("failed to create the "+d.name+" collector", err)
		}
		interval := cfg.ResolveInterval(d.interval)
		registry.Register(c, interval)
		slog.Info("collector registered", "collector", d.name, "interval", interval)
	}
}

// systemCollectorDefs is the table of host-side collectors: what each one is
// called, whether this config turns it on, and how often it runs. Split from the
// registration loop so the two collectors with no config key of their own —
// systemd and sensors, which ride on the host collector at a cadence written
// here — can be asserted without starting an agent.
func systemCollectorDefs(cfg *config.Config, sink collector.Sink, hostID uuid.UUID, hostname string) []systemCollectorDef {
	return []systemCollectorDef{
		{"host", cfg.Collectors.Host.IsEnabled(), cfg.Collectors.Host.Interval,
			func() (collector.Collector, error) { return host.New(sink, hostID, hostname, cfg.HostRoot) }},
		{"disk", cfg.Collectors.Disk.IsEnabled(), cfg.Collectors.Disk.Interval,
			func() (collector.Collector, error) { return disk.New(sink, hostID, hostname, cfg.HostRoot) }},
		// Under a host root the mounts it would read are the container's.
		{"filesystem", cfg.Collectors.Filesystem.IsEnabled() && cfg.HostRoot == "", cfg.Collectors.Filesystem.Interval,
			func() (collector.Collector, error) { return filesystem.New(sink, hostID, hostname), nil }},
		{"network", cfg.Collectors.Network.IsEnabled(), cfg.Collectors.Network.Interval,
			func() (collector.Collector, error) { return network.New(sink, hostID, hostname, cfg.HostRoot) }},
		{"process", cfg.Collectors.Process.IsEnabled(), cfg.Collectors.Process.Interval,
			func() (collector.Collector, error) {
				pc := cfg.Collectors.Process
				var scrub *process.Scrubber
				if pc.ScrubEnabled() {
					scrub = process.NewScrubber(pc.CustomSensitiveWords)
				}
				return process.New(sink, hostID, hostname, pc.Mode, pc.TopN, scrub)
			}},
		// systemd + sensors have no config key of their own: they ride on the
		// host collector and tick at the cadence written here. A missing source
		// degrades to a no-op inside the collector, not a startup failure.
		// Under a host root the agent is a container with no systemctl and no
		// way to the host's systemd, so units are not attempted at all.
		{"systemd", cfg.Collectors.Host.IsEnabled() && cfg.HostRoot == "", 30 * time.Second,
			func() (collector.Collector, error) { return systemd.New(sink, hostID, hostname), nil }},
		{"sensors", cfg.Collectors.Host.IsEnabled(), 60 * time.Second,
			func() (collector.Collector, error) { return sensors.New(sink, hostID, hostname), nil }},
		// Disk health — OFF by default (dedicated toggle). SMART runs smartctl,
		// which needs the device capabilities the SMART drop-in grants; RAID reads
		// /proc/mdstat. Both stay silent where the source is absent, and warn
		// once where it is present but unreadable — the two are worth telling
		// apart.
		{"smart", cfg.Collectors.Smart.IsEnabled(), cfg.Collectors.Smart.Interval,
			func() (collector.Collector, error) { return smart.New(sink, hostID, hostname), nil }},
		{"raid", cfg.Collectors.Raid.IsEnabled(), cfg.Collectors.Raid.Interval,
			func() (collector.Collector, error) { return raid.New(sink, hostID, hostname), nil }},
	}
}

// newK8sClient builds the shared K8s client (with the metadata allowlist applied)
// and derives the cluster id. Fatal on failure — neither K8s collection nor a node's
// identity can do without it.
func newK8sClient(cfg *config.Config) (*k8s.Client, uuid.UUID) {
	c, err := k8s.NewClient(context.Background(),
		cfg.Collectors.Kubernetes.ClusterName,
		cfg.Collectors.Kubernetes.Namespace)
	if err != nil {
		fatal("failed to create the Kubernetes client", err)
	}
	// Empty allowlist fields keep the built-in generous defaults; a set field replaces it.
	if md := cfg.Collectors.Kubernetes.Metadata; len(md.LabelAllow) > 0 {
		c.Meta.LabelAllow = md.LabelAllow
	}
	if md := cfg.Collectors.Kubernetes.Metadata; len(md.AnnotationAllow) > 0 {
		c.Meta.AnnotationAllow = md.AnnotationAllow
	}
	if md := cfg.Collectors.Kubernetes.Metadata; md.ValueMaxBytes > 0 {
		c.Meta.ValueMaxBytes = md.ValueMaxBytes
	}

	// Bounded: an unreachable apiserver should make the pod fail and be
	// restarted, visibly, rather than sit here forever looking like it started.
	idCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	clusterID, err := identity.ClusterID(idCtx, c.Clientset)
	if err != nil {
		fatal("failed to derive the cluster id from the kube-system namespace", err)
	}
	return c, clusterID
}

// startClusterAgent runs the single leader-elected cluster agent that owns the
// cluster-scoped K8s collection (all object collectors + the pod-DELETE watch).
// Returns a cleanup that cancels it. No-op when K8s is disabled.
func startClusterAgent(cfg *config.Config, exp *exporter.Exporter) []stopFunc {
	if !cfg.Collectors.Kubernetes.IsEnabled() {
		return nil
	}
	k8sClient, clusterID := newK8sClient(cfg)
	interval := cfg.ResolveInterval(cfg.Collectors.Kubernetes.Interval)

	// The Lease lives in the agent's own namespace; identity must be unique per
	// replica. Both come from the downward API (POD_NAMESPACE / POD_NAME).
	namespace := os.Getenv("POD_NAMESPACE")
	if namespace == "" {
		namespace = "hexcovery"
	}
	id := os.Getenv("POD_NAME")
	if id == "" {
		if hn, err := os.Hostname(); err == nil {
			id = hn
		} else {
			id = "hexcovery-agent-cluster"
		}
	}

	ca := k8s.NewClusterAgent(k8sClient, exp, clusterID, namespace, id, interval)
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		if err := ca.Run(ctx); err != nil {
			fatal("exiting so the Deployment restarts the pod into a new election", err)
		}
	}()
	//#nosec G706 -- namespace/id from the downward API, cluster from config: operator-controlled, not user input
	slog.Info("K8s cluster agent started", "namespace", namespace, "identity", id, "cluster", k8sClient.ClusterName)
	return []stopFunc{func() { cancel() }, serveClusterHealth(exp, ca, interval)}
}

// registerK8sCollectors starts the node-local K8s pieces: the node's pod
// informer (which also enriches container logs with pod metadata) and the
// collector of this node, its pods and their containers from the local kubelet.
// Cluster-wide objects live on the cluster agent (startClusterAgent). Returns the
// cleanups + the enricher (nil if K8s is disabled or the enricher can't start).
func registerK8sCollectors(cfg *config.Config, registry *collector.Registry, sink collector.Sink,
	k8sClient *k8s.Client, clusterID uuid.UUID) ([]stopFunc, *k8s.LogEnricher) {
	if !cfg.Collectors.Kubernetes.IsEnabled() {
		return nil, nil
	}

	nodeName := os.Getenv("NODE_NAME")
	enricher := k8s.NewLogEnricher(k8sClient.Clientset, nodeName, k8sClient.ClusterName, clusterID[:])
	nodeLocal := newNodeLocalCollector(cfg, k8sClient, clusterID, nodeName, enricher, sink)
	if nodeLocal != nil {
		nodeLocal.Follow(enricher)
	}
	if err := enricher.Start(); err != nil {
		slog.Warn("failed to start the node's pod watch: logs will not carry pod metadata "+
			"and this node, its pods and containers are not collected", "err", err)
		return nil, nil
	}
	if nodeLocal != nil {
		interval := cfg.ResolveInterval(cfg.Collectors.Kubernetes.Interval)
		registry.Register(nodeLocal, interval)
		slog.Info("collector registered", "collector", nodeLocal.Name(), "interval", interval)
	}
	return []stopFunc{enricher.Stop}, enricher
}

// newNodeLocalCollector builds the collector of this node from its kubelet, or
// returns nil — saying why — when the downward API did not give it a node.
func newNodeLocalCollector(cfg *config.Config, client *k8s.Client, clusterID uuid.UUID, nodeName string,
	enricher *k8s.LogEnricher, sink collector.Sink) *k8s.NodeLocalCollector {
	hostIP := os.Getenv("HOST_IP")
	if nodeName == "" || hostIP == "" {
		slog.Warn("NODE_NAME or HOST_IP is not set (the Helm chart sets both from the downward API): "+
			"this node, its pods and containers are not collected", "node_name", nodeName, "host_ip", hostIP)
		return nil
	}
	kc := cfg.Collectors.Kubernetes.Kubelet
	kubelet, err := k8s.NewKubeletClient(client.RestConfig, hostIP, strconv.Itoa(kc.PortOrDefault()), kc.VerifyTLS())
	if err != nil {
		fatal("failed to create the kubelet client", err)
	}
	return k8s.NewNodeLocalCollector(client, sink, clusterID, nodeName, enricher.Pods, kubelet)
}

// buildJournaldUnitFilter extracts the list of unit names to pass
// to `journalctl --unit=`. Names are normalised (no `.service`
// suffix) so the agent's filter matches what processLine looks up
// from entry.Unit after the same normalisation. Returns nil for a
// nil input — journalctl with no --unit= filters tails every unit,
// the default behavior.
func buildJournaldUnitFilter(units []config.JournaldUnit) []string {
	if len(units) == 0 {
		return nil
	}
	out := make([]string, 0, len(units))
	for _, u := range units {
		out = append(out, logs.NormaliseUnitName(u.Name))
	}
	return out
}

// buildJournaldUnitAttrs builds the per-unit attribution map. Only
// entries with at least one of Service / Project non-empty land
// in the map — units listed for filtering but without attribution
// are tailed unattributed (their lines are still sent, and belong
// to no Project).
// Map keys are normalised to match the lookup in processLine.
func buildJournaldUnitAttrs(units []config.JournaldUnit) map[string]logs.UnitAttribution {
	out := make(map[string]logs.UnitAttribution, len(units))
	for _, u := range units {
		if u.Service == "" && u.Project == "" {
			continue
		}
		out[logs.NormaliseUnitName(u.Name)] = logs.UnitAttribution{
			Service: u.Service,
			Project: u.Project,
		}
	}
	return out
}

// buildLogPathConfigs translates the YAML-shape LogsConfig into the
// runtime PathConfig shape consumed by the file tailer. Per-path
// Service / Project are the ONLY source of identity attribution: a
// global fallback would give system logs like /var/log/fail2ban.log
// the identity of the host's application.
//
// The operator-facing key is `project` (matching the dashboard's
// vocabulary); the wire-side internal field stays
// PathConfig.ServiceNamespace because that's what maps to the OTel
// attribute `service.namespace` and the `service_namespace` column.
//
// Always returns a non-nil slice (even when empty) so callers can
// pass the result straight to NewFileTailer without nil-vs-empty
// checks downstream.
func buildLogPathConfigs(lc *config.LogsConfig) []logs.PathConfig {
	out := make([]logs.PathConfig, 0, len(lc.Paths))
	for _, p := range lc.Paths {
		out = append(out, logs.PathConfig{
			Path:             p.Path,
			Labels:           p.Labels,
			Parser:           p.Parser,
			Service:          p.Service,
			ServiceNamespace: p.Project,
		})
	}
	return out
}

// knownServiceLogs maps a recognizable service to its candidate log paths/globs.
// Auto-detected at startup: a path that exists is tailed with the service name as
// identity (service.name) and deliberately NO project (service.namespace) — by
// default nothing the agent collects is placed into a dashboard Project; the
// operator opts in by configuring the path explicitly with a `project:`.
var knownServiceLogs = []struct {
	service string
	paths   []string
}{
	{"nginx", []string{"/var/log/nginx/access.log", "/var/log/nginx/error.log"}},
	{"apache", []string{"/var/log/apache2/access.log", "/var/log/apache2/error.log", "/var/log/httpd/access_log", "/var/log/httpd/error_log"}},
	{"postgresql", []string{"/var/log/postgresql/*.log"}},
	{"mysql", []string{"/var/log/mysql/error.log", "/var/log/mysqld.log"}},
	{"docker", []string{"/var/log/docker.log"}},
}

// pathExists reports whether a concrete path or glob matches at least one file.
func pathExists(p string) bool {
	matches, err := filepath.Glob(p)
	return err == nil && len(matches) > 0
}

// autodetectServiceLogPaths returns tail configs for known-service logs present
// on the host, skipping any path the operator already configured. Each carries a
// service name only — never a project (no default Project membership).
func autodetectServiceLogPaths(existing []logs.PathConfig, exists func(string) bool) []logs.PathConfig {
	seen := make(map[string]bool, len(existing))
	for _, p := range existing {
		seen[p.Path] = true
	}
	var out []logs.PathConfig
	for _, svc := range knownServiceLogs {
		for _, path := range svc.paths {
			if seen[path] || !exists(path) {
				continue
			}
			seen[path] = true
			out = append(out, logs.PathConfig{
				Path:    path,
				Labels:  map[string]string{"source": svc.service},
				Service: svc.service, // identity only — no ServiceNamespace
			})
			slog.Info("auto-detected service log", "service", svc.service, "path", path)
		}
	}
	return out
}

// registerLogCollectors starts the file tailer and the journald tailer. They
// stream on their own and are not ticker collectors, so they never enter the
// registry; the returned cleanups stop them.
func registerLogCollectors(
	cfg *config.Config, sink collector.Sink,
	hostID uuid.UUID, hostname string, k8sEnricher *k8s.LogEnricher,
) []stopFunc {
	var cleanups []stopFunc

	pathConfigs := buildLogPathConfigs(&cfg.Logs)
	// On host profiles, auto-detect common service logs (nginx/postgres/…) and
	// tail any that exist — service: identity only, never a project. Default-on,
	// disabled by logs.service_defaults: false.
	if cfg.IsHostInstall() && cfg.Logs.CollectServiceLogs() {
		pathConfigs = append(pathConfigs, autodetectServiceLogPaths(pathConfigs, pathExists)...)
	}
	if len(pathConfigs) > 0 {
		// A nil *k8s.LogEnricher must stay a nil interface for the tailer.
		var enricher logs.LogEnricher
		if k8sEnricher != nil {
			enricher = k8sEnricher
		}
		// Each path carries its own parser; auto is the default for the rest.
		tailer, err := logs.NewFileTailer(sink, hostID, hostname, pathConfigs, logs.NewAutoParser(), enricher)
		if err != nil {
			fatal("failed to create the file tailer", err)
		}
		if err := tailer.Start(); err != nil {
			fatal("failed to start the file tailer", err)
		}
		cleanups = append(cleanups, tailer.Stop)
		slog.Info("file log tailer registered", "paths", len(pathConfigs))
	}

	j := cfg.Logs.Journald
	// ShouldStart gates on explicit enable / listed units — NOT on the all_units
	// default — so a K8s-only agent (Host off → no applyLogDefaults, no units) never
	// attempts journald, which has no journalctl in the container.
	if j.ShouldStart() {
		// Default (all_units): collect EVERY unit (empty filter) and ATTRIBUTE the
		// listed units over that stream. all_units: false instead FILTERS to only the
		// listed units (`journalctl --unit=…`). Either way attribution is built from
		// the listed units; a unit without service/project stays unattributed.
		var unitFilter []string
		if !j.CollectAllUnits() {
			unitFilter = buildJournaldUnitFilter(j.Units)
		}
		unitAttrs := buildJournaldUnitAttrs(j.Units)
		var fieldScrubber *logs.FieldScrubber
		if j.ScrubFields {
			fieldScrubber = logs.NewFieldScrubber(j.CustomSensitivePatterns)
		}
		journald := logs.NewJournaldTailer(sink, hostID, hostname, unitFilter, unitAttrs,
			logs.WithCoredumpPayload(j.CoredumpPayload),
			logs.WithFieldScrubber(fieldScrubber))
		journald.CursorFile = filepath.Join(stateDirectory(), "journald-cursor")
		if err := journald.Start(); err != nil {
			// Non-fatal: a host/container without journalctl must not crash the agent.
			slog.Warn("journald tailer unavailable, skipping", "err", err)
		} else {
			cleanups = append(cleanups, journald.Stop)
			slog.Info("journald tailer registered",
				"all_units", j.CollectAllUnits(), "filtered", len(unitFilter), "attributed", len(unitAttrs))
		}
	}

	return cleanups
}

func usage() {
	fmt.Fprintf(flag.CommandLine.Output(), `Hexcovery Agent — collects system, Kubernetes and log telemetry and ships it to Hexcovery.

Usage:
  hexcovery-agent [flags]
  hexcovery-agent version

Flags:
`)
	flag.PrintDefaults()
	fmt.Fprint(flag.CommandLine.Output(), `
The agent runs as a systemd service; install it with the one-liner rather than
by hand, since the unit, the service user and the config are part of the install:

  sh -c "$(curl -fsSL https://get.hexcovery.com/agent)"

Docs: https://docs.hexcovery.com/data-collection/agent-linux/
`)
}
