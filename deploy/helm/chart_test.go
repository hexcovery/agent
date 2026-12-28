// Package helm renders the chart with `helm template` and pins the security
// invariants of the manifests: what each ServiceAccount may read, which
// workload runs under which account, and how the pods are hardened.
package helm

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/hexcovery/agent/internal/config"
)

type manifest map[string]any

// helmTemplate renders the chart with the default test values plus extraArgs.
func helmTemplate(t *testing.T, extraArgs ...string) ([]byte, error) {
	t.Helper()
	// helm is what these tests interrogate — they assert on what it renders —
	// so without it there is nothing to check and every test below would pass
	// by evaporating. A developer without helm can still work; CI cannot, or
	// dropping azure/setup-helm from a workflow would silently take the chart's
	// security invariants with it and leave the run green.
	if _, err := exec.LookPath("helm"); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("helm is not installed, so the chart invariants cannot be checked (the workflow installs it with azure/setup-helm)")
		}
		t.Skip("helm is not installed: the chart tests need it (brew install helm)")
	}
	args := []string{"template", "hexcovery-agent", "agent", "--namespace", "hexcovery", "--set", "server.apiKey=test"}
	args = append(args, extraArgs...)
	return exec.Command("helm", args...).CombinedOutput()
}

// render returns the chart's documents keyed by "Kind/name".
func render(t *testing.T, extraArgs ...string) map[string]manifest {
	t.Helper()
	out, err := helmTemplate(t, extraArgs...)
	if err != nil {
		t.Fatalf("helm template: %v\n%s", err, out)
	}
	docs := map[string]manifest{}
	for _, raw := range strings.Split(string(out), "\n---") {
		// Decode into the plain map type so nested mappings come out as
		// map[string]any, which the helpers below assert on.
		var m map[string]any
		if err := yaml.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatalf("parse rendered document: %v\n%s", err, raw)
		}
		if m["kind"] == nil {
			continue
		}
		name := dig(m, "metadata", "name")
		docs[m["kind"].(string)+"/"+name.(string)] = manifest(m)
	}
	return docs
}

// dig walks nested maps; nil when a key is missing.
func dig(m any, path ...string) any {
	cur := m
	for _, key := range path {
		switch v := cur.(type) {
		case manifest:
			cur = v[key]
		case map[string]any:
			cur = v[key]
		default:
			return nil
		}
	}
	return cur
}

func mustDoc(t *testing.T, docs map[string]manifest, key string) manifest {
	t.Helper()
	m, ok := docs[key]
	if !ok {
		keys := make([]string, 0, len(docs))
		for k := range docs {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		t.Fatalf("%s not rendered; rendered: %v", key, keys)
	}
	return m
}

// ruleSet flattens a (Cluster)Role into resource → sorted verbs, resources
// qualified by API group ("apps/deployments", core left bare).
func ruleSet(t *testing.T, role manifest) map[string][]string {
	t.Helper()
	out := map[string][]string{}
	rules, _ := role["rules"].([]any)
	for _, r := range rules {
		rule := r.(map[string]any)
		groups, _ := rule["apiGroups"].([]any)
		resources, _ := rule["resources"].([]any)
		verbs, _ := rule["verbs"].([]any)
		for _, g := range groups {
			for _, res := range resources {
				key := res.(string)
				if g.(string) != "" {
					key = g.(string) + "/" + key
				}
				for _, v := range verbs {
					out[key] = append(out[key], v.(string))
				}
				slices.Sort(out[key])
			}
		}
	}
	return out
}

// container returns the single container of a workload's pod template.
func container(t *testing.T, docs map[string]manifest, key string) map[string]any {
	t.Helper()
	containers, _ := dig(mustDoc(t, docs, key), "spec", "template", "spec", "containers").([]any)
	if len(containers) != 1 {
		t.Fatalf("%s has %d containers, want 1", key, len(containers))
	}
	return containers[0].(map[string]any)
}

// workloadContainers returns every container of every workload, keyed by
// "Kind/name[container]". The hardening assertions iterate over this rather
// than over the two workloads we know about, so a sidecar or a new workload is
// held to the same bar the day it is added instead of the day someone
// remembers to extend the test.
func workloadContainers(t *testing.T, docs map[string]manifest) map[string]map[string]any {
	t.Helper()
	kinds := []string{"DaemonSet", "Deployment", "StatefulSet", "Job", "CronJob"}
	out := map[string]map[string]any{}
	for key, doc := range docs {
		kind, _ := doc["kind"].(string)
		if !slices.Contains(kinds, kind) {
			continue
		}
		for _, field := range []string{"containers", "initContainers"} {
			list, _ := dig(doc, "spec", "template", "spec", field).([]any)
			for _, c := range list {
				cm, ok := c.(map[string]any)
				if !ok {
					continue
				}
				name, _ := cm["name"].(string)
				out[key+"["+name+"]"] = cm
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("no workload containers rendered")
	}
	return out
}

// apiKeyRef returns the Secret name and key the container reads HEXCOVERY_API_KEY from.
func apiKeyRef(t *testing.T, c map[string]any) (name, key any) {
	t.Helper()
	envs, _ := c["env"].([]any)
	for _, e := range envs {
		if dig(e, "name") == "HEXCOVERY_API_KEY" {
			return dig(e, "valueFrom", "secretKeyRef", "name"), dig(e, "valueFrom", "secretKeyRef", "key")
		}
	}
	t.Fatal("HEXCOVERY_API_KEY env not found")
	return nil, nil
}

const (
	daemonSetKey  = "DaemonSet/hexcovery-agent"
	deploymentKey = "Deployment/hexcovery-agent-cluster"
)

func TestEachWorkloadSelectsOnlyItsOwnPods(t *testing.T) {
	docs := render(t)
	node := mustDoc(t, docs, daemonSetKey)
	cluster := mustDoc(t, docs, deploymentKey)
	selects := func(workload, podsOf manifest) bool {
		selector, _ := dig(workload, "spec", "selector", "matchLabels").(map[string]any)
		labels, _ := dig(podsOf, "spec", "template", "metadata", "labels").(map[string]any)
		if len(selector) == 0 || len(labels) == 0 {
			t.Fatalf("no selector or no pod labels rendered: %v, %v", selector, labels)
		}
		for k, v := range selector {
			if labels[k] != v {
				return false
			}
		}
		return true
	}
	if !selects(node, node) || !selects(cluster, cluster) {
		t.Error("a workload does not select its own pods")
	}
	if selects(node, cluster) || selects(cluster, node) {
		t.Error("the DaemonSet and the cluster agent select each other's pods: `kubectl logs ds/…` would show the wrong one")
	}
}

func TestPodsUseTheRuntimeDefaultSeccompProfile(t *testing.T) {
	docs := render(t)
	for _, key := range []string{daemonSetKey, deploymentKey} {
		if got := dig(container(t, docs, key), "securityContext", "seccompProfile", "type"); got != "RuntimeDefault" {
			t.Errorf("%s seccompProfile.type = %v, want RuntimeDefault", key, got)
		}
	}
}

// The agent answers the probes only where HEALTH_PORT is set, so the port it is
// told and the port Kubernetes asks must be the same one.
func TestProbesAskThePortTheAgentIsTold(t *testing.T) {
	for _, c := range []struct {
		args []string
		port int
	}{
		{nil, 5317},
		{[]string{"--set", "healthPort=6000"}, 6000},
		{[]string{"--set", "healthPort=null"}, 5317}, // --reuse-values from a release without the key
	} {
		docs := render(t, c.args...)
		for _, key := range []string{daemonSetKey, deploymentKey} {
			ctr := container(t, docs, key)
			told := ""
			envs, _ := ctr["env"].([]any)
			for _, e := range envs {
				if dig(e, "name") == "HEALTH_PORT" {
					told, _ = dig(e, "value").(string)
				}
			}
			if told != strconv.Itoa(c.port) {
				t.Errorf("%s %v: HEALTH_PORT = %q, want %d", key, c.args, told, c.port)
			}
			for probe, path := range map[string]string{"livenessProbe": "/live", "readinessProbe": "/ready"} {
				if got := dig(ctr, probe, "httpGet", "path"); got != path {
					t.Errorf("%s %s path = %v, want %s", key, probe, got, path)
				}
				if got := dig(ctr, probe, "httpGet", "port"); got != c.port {
					t.Errorf("%s %v: %s port = %v, want %d", key, c.args, probe, got, c.port)
				}
			}
		}
	}
}

// The chart declares these on every container, and a YAML template is exactly
// the kind of file where a securityContext line gets lost in a reorganization
// without anything saying so — you find out by looking at a pod months later.
func TestEveryContainerIsHardened(t *testing.T) {
	for name, c := range workloadContainers(t, render(t)) {
		sc, _ := dig(c, "securityContext").(map[string]any)
		if sc == nil {
			t.Errorf("%s has no securityContext at all", name)
			continue
		}
		for field, want := range map[string]any{
			"privileged":               false,
			"readOnlyRootFilesystem":   true,
			"allowPrivilegeEscalation": false,
		} {
			if got := dig(sc, field); got != want {
				t.Errorf("%s %s = %v, want %v", name, field, got, want)
			}
		}
		drop, _ := dig(sc, "capabilities", "drop").([]any)
		if len(drop) != 1 || drop[0] != "ALL" {
			t.Errorf("%s capabilities.drop = %v, want [ALL]", name, drop)
		}
		if add := dig(sc, "capabilities", "add"); add != nil {
			t.Errorf("%s adds capabilities by default: %v", name, add)
		}
	}
}

// extraCapabilities is the documented way in, so it has to work — and the
// default has to stay closed. Asserting only the default would let a broken
// knob pass; asserting only the knob would let the default drift open.
func TestExtraCapabilitiesAreOptInOnly(t *testing.T) {
	docs := render(t, "--set", "hostAccess.extraCapabilities={SYS_PTRACE}")
	add, _ := dig(container(t, docs, daemonSetKey), "securityContext", "capabilities", "add").([]any)
	if len(add) != 1 || add[0] != "SYS_PTRACE" {
		t.Errorf("capabilities.add with extraCapabilities set = %v, want [SYS_PTRACE]", add)
	}
}

// The cluster agent only talks to the API server, so unlike the DaemonSet it is
// never the one that needs root.
func TestClusterAgentIsAlwaysNonRoot(t *testing.T) {
	sc := dig(container(t, render(t), deploymentKey), "securityContext")
	if dig(sc, "runAsNonRoot") != true || dig(sc, "runAsUser") != 65532 || dig(sc, "runAsGroup") != 65532 {
		t.Errorf("cluster agent securityContext = %v, want runAsNonRoot + UID/GID 65532", sc)
	}
}

// internal/memlimit reads the cgroup's cap and hands it to the GC, so a chart
// that stops setting a memory limit silently disarms that: the agent goes back
// to growing until the kernel kills it.
func TestEveryContainerHasResourceLimits(t *testing.T) {
	for name, c := range workloadContainers(t, render(t)) {
		if got := dig(c, "resources", "limits", "memory"); got == nil {
			t.Errorf("%s has no memory limit, which disarms internal/memlimit", name)
		}
		if got := dig(c, "resources", "limits", "cpu"); got == nil {
			t.Errorf("%s has no cpu limit", name)
		}
	}
}

// Host namespaces are off in the defaults, not removed from the product: the
// point is that turning them on stays a decision someone makes in a values
// file, never something a template change does quietly.
func TestHostNamespacesAreOffByDefault(t *testing.T) {
	docs := render(t)
	for _, key := range []string{daemonSetKey, deploymentKey} {
		spec := dig(mustDoc(t, docs, key), "spec", "template", "spec")
		for _, field := range []string{"hostNetwork", "hostPID", "hostIPC"} {
			if got := dig(spec, field); got != nil && got != false {
				t.Errorf("%s %s = %v, want unset", key, field, got)
			}
		}
	}
}

// Container-log collection is the only reason the DaemonSet runs as root;
// without it the pod is pinned non-root like the cluster agent.
func TestDaemonSetIsNonRootWithoutContainerLogs(t *testing.T) {
	for _, off := range []string{"logs.containerLogs.enabled=false", "logs.enabled=false"} {
		docs := render(t, "--set", off, "--set", "hostMetrics.enabled=false")
		sc := dig(container(t, docs, daemonSetKey), "securityContext")
		if dig(sc, "runAsNonRoot") != true || dig(sc, "runAsUser") != 65532 || dig(sc, "runAsGroup") != 65532 {
			t.Errorf("%s: DaemonSet securityContext = %v, want runAsNonRoot + UID/GID 65532", off, sc)
		}
		if volumes, _ := dig(mustDoc(t, docs, daemonSetKey), "spec", "template", "spec", "volumes").([]any); len(volumes) != 1 {
			t.Errorf("%s without host metrics: DaemonSet mounts %d volumes, want only the config", off, len(volumes))
		}
	}

	withLogs := render(t)
	if got := dig(container(t, withLogs, daemonSetKey), "securityContext", "runAsUser"); got != 0 {
		t.Errorf("DaemonSet with container logs runAsUser = %v, want 0", got)
	}
	volumes, _ := dig(mustDoc(t, withLogs, daemonSetKey), "spec", "template", "spec", "volumes").([]any)
	for _, v := range volumes {
		if dig(v, "name") == "varlogpods" && dig(v, "hostPath", "type") != "Directory" {
			t.Errorf("/var/log/pods hostPath type = %v, want Directory (never create it on the node)", dig(v, "hostPath", "type"))
		}
	}
}

// Host metrics read the node's /proc and /sys, mounted read-only and never
// created; the host's root filesystem is not mounted at all — the node's disks
// come from the kubelet.
func TestHostMetricsMountProcAndSysReadOnly(t *testing.T) {
	docs := render(t)
	ds := mustDoc(t, docs, daemonSetKey)
	hostPaths := map[string]string{}
	for _, v := range dig(ds, "spec", "template", "spec", "volumes").([]any) {
		if p, ok := dig(v, "hostPath", "path").(string); ok {
			hostPaths[dig(v, "name").(string)] = p
			if dig(v, "hostPath", "type") != "Directory" {
				t.Errorf("hostPath %s type = %v, want Directory", p, dig(v, "hostPath", "type"))
			}
		}
	}
	mounts := map[string]any{}
	for _, m := range dig(container(t, docs, daemonSetKey), "volumeMounts").([]any) {
		if _, isHost := hostPaths[dig(m, "name").(string)]; isHost {
			mounts[hostPaths[dig(m, "name").(string)]] = dig(m, "mountPath")
			if dig(m, "readOnly") != true {
				t.Errorf("host mount %v is writable", dig(m, "mountPath"))
			}
		}
	}
	want := map[string]any{"/proc": "/host/proc", "/sys": "/host/sys", "/var/log/pods": "/var/log/pods"}
	if len(mounts) != len(want) {
		t.Errorf("host mounts = %v, want exactly %v", mounts, want)
	}
	for src, dst := range want {
		if mounts[src] != dst {
			t.Errorf("host %s mounted at %v, want %v", src, mounts[src], dst)
		}
	}
	if cfg := configYAML(t, docs, "ConfigMap/hexcovery-agent"); !strings.Contains(cfg, "host_root: /host") {
		t.Errorf("node config does not point the collectors at the host root:\n%s", cfg)
	}

	off := render(t, "--set", "hostMetrics.enabled=false")
	if cfg := configYAML(t, off, "ConfigMap/hexcovery-agent"); strings.Contains(cfg, "host_root") {
		t.Errorf("host_root rendered with hostMetrics disabled:\n%s", cfg)
	}
}

// `helm upgrade --reuse-values` from a release that predates these keys renders
// without them. The chart must still render a config the agent loads, with
// the defaults: host metrics on, kubelet verified on 10250.
func TestReleaseValuesWithoutNewKeysStillRender(t *testing.T) {
	t.Setenv("HEXCOVERY_API_KEY", "hx_test")
	docs := render(t, "--set", "kubelet=null", "--set", "hostMetrics=null")

	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(configYAML(t, docs, "ConfigMap/hexcovery-agent")), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("the node config does not load without the new keys: %v", err)
	}
	if k := cfg.Collectors.Kubernetes.Kubelet; !k.VerifyTLS() || k.PortOrDefault() != 10250 {
		t.Errorf("kubelet = verify %v port %d, want the defaults", k.VerifyTLS(), k.PortOrDefault())
	}
	if cfg.HostRoot != "/host" || !cfg.Collectors.Host.IsEnabled() {
		t.Errorf("host metrics off without the key: host_root %q host %v", cfg.HostRoot, cfg.Collectors.Host.IsEnabled())
	}
	mounts := 0
	for _, v := range dig(mustDoc(t, docs, daemonSetKey), "spec", "template", "spec", "volumes").([]any) {
		if p := dig(v, "hostPath", "path"); p == "/proc" || p == "/sys" {
			mounts++
		}
	}
	if mounts != 2 {
		t.Errorf("host /proc and /sys mounts = %d, want 2", mounts)
	}
}

// The DaemonSet tolerates every NoSchedule taint to run on every node. The
// cluster agent must not inherit that: the cordon is a NoSchedule taint, so a
// cluster agent evicted by a drain would be rescheduled onto the node being
// drained and die with it, missing that node's deletion.
func TestClusterAgentDoesNotTolerateTheCordon(t *testing.T) {
	docs := render(t)
	if got := dig(mustDoc(t, docs, deploymentKey), "spec", "template", "spec", "tolerations"); got != nil {
		t.Errorf("cluster agent tolerations = %v, want none by default", got)
	}
	dsTolerations, _ := dig(mustDoc(t, docs, daemonSetKey), "spec", "template", "spec", "tolerations").([]any)
	if len(dsTolerations) != 1 || dig(dsTolerations[0], "operator") != "Exists" || dig(dsTolerations[0], "effect") != "NoSchedule" {
		t.Errorf("DaemonSet tolerations = %v, want every NoSchedule taint", dsTolerations)
	}

	custom := render(t, "--set", "clusterAgent.tolerations[0].key=dedicated", "--set", "clusterAgent.tolerations[0].operator=Exists")
	got, _ := dig(mustDoc(t, custom, deploymentKey), "spec", "template", "spec", "tolerations").([]any)
	if len(got) != 1 || dig(got[0], "key") != "dedicated" {
		t.Errorf("clusterAgent.tolerations not applied: %v", got)
	}
}

// The node agent dials its own kubelet at the node IP from the downward API.
func TestDaemonSetGetsTheNodeIP(t *testing.T) {
	envs, _ := dig(container(t, render(t), daemonSetKey), "env").([]any)
	for _, e := range envs {
		if dig(e, "name") == "HOST_IP" {
			if got := dig(e, "valueFrom", "fieldRef", "fieldPath"); got != "status.hostIP" {
				t.Errorf("HOST_IP from %v, want status.hostIP", got)
			}
			return
		}
	}
	t.Fatal("HOST_IP is not set on the DaemonSet")
}

func TestExistingSecretReplacesTheChartSecret(t *testing.T) {
	docs := render(t, "--set", "server.apiKey=", "--set", "server.existingSecret=my-key", "--set", "server.existingSecretKey=token")
	if _, ok := docs["Secret/hexcovery-agent"]; ok {
		t.Error("a Secret is rendered even though server.existingSecret is set")
	}
	for _, key := range []string{daemonSetKey, deploymentKey} {
		name, secretKey := apiKeyRef(t, container(t, docs, key))
		if name != "my-key" || secretKey != "token" {
			t.Errorf("%s reads the API key from %v/%v, want my-key/token", key, name, secretKey)
		}
	}

	defaults := render(t)
	mustDoc(t, defaults, "Secret/hexcovery-agent")
	name, secretKey := apiKeyRef(t, container(t, defaults, daemonSetKey))
	if name != "hexcovery-agent" || secretKey != "api-key" {
		t.Errorf("default API key ref = %v/%v, want hexcovery-agent/api-key", name, secretKey)
	}
}

// The chart writes a config file the binary then has to parse, and nothing
// else checks that the two agree: the rendered YAML loads and the values reach
// the parsed config. Loading it here exercises the real K8s path: the API key
// arrives from the Secret as an environment variable, not from the file.
func TestRenderedConfigIsLoadableByTheAgent(t *testing.T) {
	t.Setenv("HEXCOVERY_API_KEY", "hx_test")
	docs := render(t, "--set", "collectors.kubernetes.clusterName=test-cluster",
		"--set", "kubelet.tlsVerify=false", "--set", "kubelet.port=10255")

	load := func(key string) *config.Config {
		path := filepath.Join(t.TempDir(), "config.yaml")
		if err := os.WriteFile(path, []byte(configYAML(t, docs, key)), 0o600); err != nil {
			t.Fatalf("write rendered config: %v", err)
		}
		cfg, err := config.Load(path)
		if err != nil {
			t.Fatalf("%s renders a config the agent cannot load: %v", key, err)
		}
		return cfg
	}
	for _, key := range []string{"ConfigMap/hexcovery-agent", "ConfigMap/hexcovery-agent-cluster"} {
		if got := load(key).Collectors.Kubernetes.ClusterName; got != "test-cluster" {
			t.Errorf("%s: clusterName reached the parsed config as %q", key, got)
		}
	}

	node := load("ConfigMap/hexcovery-agent")
	if k := node.Collectors.Kubernetes.Kubelet; k.VerifyTLS() || k.PortOrDefault() != 10255 {
		t.Errorf("kubelet values did not reach the node config: verify=%v port=%d", k.VerifyTLS(), k.PortOrDefault())
	}
	if node.HostRoot != "/host" {
		t.Errorf("host_root = %q, want /host", node.HostRoot)
	}
	for name, c := range map[string]config.CollectorConfig{
		"host": node.Collectors.Host, "disk": node.Collectors.Disk, "network": node.Collectors.Network,
	} {
		if !c.IsEnabled() {
			t.Errorf("host metrics on but the %s collector is off", name)
		}
	}
	if node.Collectors.Filesystem.IsEnabled() || node.Collectors.Process.IsEnabled() {
		t.Error("filesystem/process collectors on: the node's disks come from the kubelet and processes are opt-in")
	}
}

// configYAML returns the agent config the named ConfigMap carries.
func configYAML(t *testing.T, docs map[string]manifest, key string) string {
	t.Helper()
	cfg := dig(mustDoc(t, docs, key), "data", "config.yaml")
	s, ok := cfg.(string)
	if !ok {
		t.Fatalf("%s has no config.yaml", key)
	}
	return s
}

// Neither an API key nor an existing Secret is a mistake worth catching at
// install time, not as a crash loop.
func TestMissingAPIKeyFailsAtTemplateTime(t *testing.T) {
	out, err := helmTemplate(t, "--set", "server.apiKey=")
	if err == nil {
		t.Fatal("helm template succeeded without an API key")
	}
	if !strings.Contains(string(out), "server.apiKey") || !strings.Contains(string(out), "server.existingSecret") {
		t.Errorf("error must name both options, got:\n%s", out)
	}
}

// The node agent reads its node's pods, its own Node object and its kubelet's
// stats and cadvisor metrics — and nothing else. nodes/proxy is the one to keep
// out: it would open every kubelet endpoint, container logs and exec included.
func TestNodeServiceAccountReadsOnlyItsNodeAndPods(t *testing.T) {
	docs := render(t)
	got := ruleSet(t, mustDoc(t, docs, "ClusterRole/hexcovery-agent-node"))
	want := map[string][]string{
		"namespaces":    {"get"},
		"pods":          {"get", "list", "watch"},
		"nodes":         {"get"},
		"nodes/stats":   {"get"},
		"nodes/metrics": {"get"},
	}
	if len(got) != len(want) {
		t.Fatalf("node role rules = %v, want exactly %v", got, want)
	}
	for res, verbs := range want {
		if !slices.Equal(got[res], verbs) {
			t.Errorf("node role %s verbs = %v, want %v", res, got[res], verbs)
		}
	}
}

// The cluster agent reads cluster-wide objects and nothing else: no logs, no
// kubelet stats, no secrets, no exec, and never a write outside the Lease.
// Nodes are the node agents' to report: the cluster agent only watches them for
// their deletion, so it gets list/watch on nodes and nothing under them.
func TestClusterRoleIsReadOnlyAndExcludesSensitiveResources(t *testing.T) {
	docs := render(t)
	rules := ruleSet(t, mustDoc(t, docs, "ClusterRole/hexcovery-agent-cluster"))
	if got := rules["nodes"]; !slices.Equal(got, []string{"list", "watch"}) {
		t.Errorf("cluster role nodes verbs = %v, want [list watch] (the node informer, for deletions)", got)
	}
	for _, forbidden := range []string{"pods/log", "nodes/stats", "nodes/metrics", "nodes/proxy", "metrics.k8s.io/nodes",
		"persistentvolumes", "secrets", "pods/exec", "configmaps"} {
		if _, ok := rules[forbidden]; ok {
			t.Errorf("cluster role grants %s, which the agent never reads", forbidden)
		}
	}
	for res, verbs := range rules {
		for _, v := range verbs {
			if v != "get" && v != "list" && v != "watch" {
				t.Errorf("cluster role grants %s on %s; only get/list/watch are allowed", v, res)
			}
		}
	}
	for _, needed := range []string{"namespaces", "pods", "events", "persistentvolumeclaims",
		"apps/deployments", "apps/replicasets", "batch/jobs", "batch/cronjobs",
		"autoscaling/horizontalpodautoscalers", "metrics.k8s.io/pods"} {
		if _, ok := rules[needed]; !ok {
			t.Errorf("cluster role lacks %s, which the collectors read", needed)
		}
	}
}

// Other workloads of the namespace may elect their leaders there too: the agent
// touches its own Lease only.
func TestLeaderRoleIsLimitedToItsLease(t *testing.T) {
	rules, _ := mustDoc(t, render(t), "Role/hexcovery-agent-leader")["rules"].([]any)
	for _, rule := range rules {
		verbs, _ := dig(rule, "verbs").([]any)
		names, _ := dig(rule, "resourceNames").([]any)
		onlyCreate := len(verbs) == 1 && verbs[0] == "create"
		onlyItsLease := len(names) == 1 && names[0] == "hexcovery-agent-cluster"
		if !onlyCreate && !onlyItsLease {
			t.Errorf("leader role grants %v on leases %v", verbs, names)
		}
	}
	if len(rules) != 2 {
		t.Errorf("leader role has %d rules, want one for the create and one for the agent's Lease", len(rules))
	}
}

func TestWorkloadsRunUnderSeparateServiceAccounts(t *testing.T) {
	docs := render(t)
	account := func(key string) any {
		return dig(mustDoc(t, docs, key), "spec", "template", "spec", "serviceAccountName")
	}
	if got := account("DaemonSet/hexcovery-agent"); got != "hexcovery-agent" {
		t.Errorf("DaemonSet serviceAccountName = %v, want hexcovery-agent", got)
	}
	if got := account("Deployment/hexcovery-agent-cluster"); got != "hexcovery-agent-cluster" {
		t.Errorf("Deployment serviceAccountName = %v, want hexcovery-agent-cluster", got)
	}
	subject := func(key string) any {
		subjects, _ := mustDoc(t, docs, key)["subjects"].([]any)
		if len(subjects) != 1 {
			t.Fatalf("%s subjects = %v, want exactly one", key, subjects)
		}
		return dig(subjects[0], "name")
	}
	if got := subject("ClusterRoleBinding/hexcovery-agent-node"); got != "hexcovery-agent" {
		t.Errorf("node binding subject = %v, want hexcovery-agent", got)
	}
	if got := subject("ClusterRoleBinding/hexcovery-agent-cluster"); got != "hexcovery-agent-cluster" {
		t.Errorf("cluster binding subject = %v, want hexcovery-agent-cluster", got)
	}
	if got := subject("RoleBinding/hexcovery-agent-leader"); got != "hexcovery-agent-cluster" {
		t.Errorf("leader Lease binding subject = %v, want hexcovery-agent-cluster", got)
	}
	mustDoc(t, docs, "ServiceAccount/hexcovery-agent")
	mustDoc(t, docs, "ServiceAccount/hexcovery-agent-cluster")
}
