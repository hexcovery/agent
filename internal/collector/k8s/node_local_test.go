package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	statsapi "k8s.io/kubelet/pkg/apis/stats/v1alpha1"

	"github.com/hexcovery/agent/internal/collector/collectortest"
)

const fixtureNode = "node-1"

// fakeKubelet serves the testdata kubelet responses, or fails on demand.
type fakeKubelet struct {
	summary     *statsapi.Summary
	cadvisor    map[string]cadvisorContainer
	summaryErr  error
	cadvisorErr error
}

func (f *fakeKubelet) Summary(context.Context) (*statsapi.Summary, error) {
	return f.summary, f.summaryErr
}

func (f *fakeKubelet) Cadvisor(context.Context) (map[string]cadvisorContainer, error) {
	return f.cadvisor, f.cadvisorErr
}

func fixtureKubelet(t *testing.T) *fakeKubelet {
	t.Helper()
	var s statsapi.Summary
	if err := json.Unmarshal(readFixture(t, "kubelet-summary.json"), &s); err != nil {
		t.Fatal(err)
	}
	k, _ := kubeletServer(t)
	cad, err := kubeletFor(t, k, false).Cadvisor(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return &fakeKubelet{summary: &s, cadvisor: cad}
}

func fixtureNodeObject() *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: fixtureNode, Labels: map[string]string{"app.kubernetes.io/name": "x"}},
		Spec:       corev1.NodeSpec{Unschedulable: true},
		Status: corev1.NodeStatus{
			Capacity: corev1.ResourceList{
				corev1.ResourceCPU:              resource.MustParse("4"),
				corev1.ResourceMemory:           resource.MustParse("8Gi"),
				corev1.ResourcePods:             resource.MustParse("110"),
				corev1.ResourceEphemeralStorage: resource.MustParse("18253459456"),
			},
			Allocatable: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("3500m"),
				corev1.ResourceMemory: resource.MustParse("7Gi"),
				corev1.ResourcePods:   resource.MustParse("110"),
			},
			Conditions: []corev1.NodeCondition{
				{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
				{Type: corev1.NodeDiskPressure, Status: corev1.ConditionFalse},
			},
		},
	}
}

func fixturePod(ns, name, uid string, owner metav1.OwnerReference, containers ...string) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: ns, Name: name, UID: types.UID(uid),
			OwnerReferences: []metav1.OwnerReference{owner},
			Annotations:     map[string]string{AnnotationServiceNamespace: "Shop"},
		},
		Spec:   corev1.PodSpec{NodeName: fixtureNode},
		Status: corev1.PodStatus{Phase: corev1.PodRunning, QOSClass: corev1.PodQOSBurstable},
	}
	for _, c := range containers {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{
			Name: c, Image: "img/" + c,
			Resources: corev1.ResourceRequirements{Limits: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m")}},
		})
		p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{
			Name: c, Ready: true, RestartCount: 2, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		})
	}
	return p
}

func fixturePods() []*corev1.Pod {
	return []*corev1.Pod{
		fixturePod("shop", "web-76cc5d4c56-4frqv", "11111111-1111-4111-8111-111111111111",
			controller("ReplicaSet", "web-76cc5d4c56"), "web"),
		fixturePod("shop", "worker-6d54548c55-64jwd", "22222222-2222-4222-8222-222222222222",
			controller("ReplicaSet", "worker-6d54548c55"), "worker"),
		fixturePod("kube-system", "csi-node-g9bl2", "33333333-3333-4333-8333-333333333333",
			controller("DaemonSet", "csi-node"), "csi-node-driver-registrar", "csi-plugin"),
	}
}

func newNodeLocalForTest(t *testing.T, kubelet kubeletReader, pods []*corev1.Pod) (*NodeLocalCollector, *collectortest.Sink) {
	t.Helper()
	client := &Client{
		Clientset:   fake.NewSimpleClientset(fixtureNodeObject()),
		ClusterName: "test-cluster",
		Meta:        DefaultMetadataConfig(),
	}
	sink := &collectortest.Sink{}
	c := NewNodeLocalCollector(client, sink, uuid.New(), fixtureNode,
		func() ([]*corev1.Pod, error) { return pods, nil }, kubelet)
	return c, sink
}

type expectation struct {
	field     string
	got, want float64
}

// num is a field's value, -1 when it is absent.
func num[T number](p *T) float64 {
	if p == nil {
		return -1
	}
	return float64(*p)
}

// expectAll compares every field, float32 fields to within their precision.
func expectAll(t *testing.T, what string, exps []expectation) {
	t.Helper()
	for _, e := range exps {
		if math.Abs(e.got-e.want) > math.Abs(e.want)*1e-5+1e-9 {
			t.Errorf("%s %s = %v, want %v", what, e.field, e.got, e.want)
		}
	}
}

func sent(sink *collectortest.Sink) (nodes []*ingestpb.K8SNodeMetric, pods []*ingestpb.K8SPodMetric, ctrs []*ingestpb.K8SContainerMetric) {
	for _, m := range sink.Messages() {
		nodes = append(nodes, m.K8sNodes...)
		pods = append(pods, m.K8sPods...)
		ctrs = append(ctrs, m.K8sContainers...)
	}
	return nodes, pods, ctrs
}

func TestNodeLocal_NodeFromTheKubeletAndTheNodeObject(t *testing.T) {
	c, sink := newNodeLocalForTest(t, fixtureKubelet(t), fixturePods())
	if err := c.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	nodes, _, _ := sent(sink)
	if len(nodes) != 1 {
		t.Fatalf("node metrics = %d, want 1", len(nodes))
	}
	n := nodes[0]
	expectAll(t, "node", []expectation{
		{"fs_capacity_bytes", num(n.FsCapacityBytes), 18253459456},
		{"fs_used_bytes", num(n.FsUsedBytes), 13542998016},
		{"fs_available_bytes", num(n.FsAvailableBytes), 4693684224},
		{"fs_inodes_total", num(n.FsInodesTotal), 2310144},
		{"fs_inodes_used", num(n.FsInodesUsed), 141244},
		{"fs_inodes_used_pct", num(n.FsInodesUsedPct), 141244.0 / 2310144 * 100},
		{"fs_used_pct", num(n.FsUsedPct), 13542998016.0 / 18253459456.0 * 100},
		{"imagefs_capacity_bytes", num(n.ImagefsCapacityBytes), 18253459456},
		{"imagefs_used_bytes", num(n.ImagefsUsedBytes), 7768018944},
		{"imagefs_available_bytes", num(n.ImagefsAvailableBytes), 4693684224},
		{"imagefs_used_pct", num(n.ImagefsUsedPct), 7768018944.0 / 18253459456.0 * 100},
		{"mem_used_bytes", num(n.MemUsedBytes), 6428004352},
		{"mem_used_pct", num(n.MemUsedPct), 6428004352.0 / (7 << 30) * 100},
		{"mem_working_set_bytes", num(n.MemWorkingSetBytes), 2549768192},
		{"mem_working_set_pct", num(n.MemWorkingSetPct), 2549768192.0 / (7 << 30) * 100},
		{"cpu_used_cores", num(n.CpuUsedCores), 0.119613809},
		{"cpu_used_pct", num(n.CpuUsedPct), 0.119613809 / 3.5 * 100},
		{"cpu_capacity_cores", float64(n.CpuCapacityCores), 4},
		{"pods_capacity", float64(n.PodsCapacity), 110},
		{"ephemeral_storage_capacity_bytes", float64(n.EphemeralStorageCapacityBytes), 18253459456},
		{"pods_running", num(n.PodsRunning), 3},
		{"pods_used_pct", num(n.PodsUsedPct), 3.0 / 110 * 100},
	})
	if !n.Ready || n.DiskPressure || !n.Unschedulable {
		t.Errorf("ready/disk pressure/unschedulable = %t/%t/%t, want true/false/true", n.Ready, n.DiskPressure, n.Unschedulable)
	}
	if n.Labels["app.kubernetes.io/name"] != "x" {
		t.Errorf("node labels not carried: %v", n.Labels)
	}
}

// A node's share is what its pods still hold: a finished pod reserves nothing, one
// that is starting already does.
func TestNodeLocal_NodeRequestsAndLimits(t *testing.T) {
	withPhase := func(name string, phase corev1.PodPhase) *corev1.Pod {
		p := fixturePod("shop", name, name, controller("ReplicaSet", "web-abc"))
		p.Spec.Containers = []corev1.Container{container("700m", "1Gi", "3500m", "7Gi")}
		p.Status.Phase = phase
		return p
	}
	pods := []*corev1.Pod{
		withPhase("running", corev1.PodRunning), withPhase("starting", corev1.PodPending),
		withPhase("done", corev1.PodSucceeded), withPhase("failed", corev1.PodFailed),
	}
	c, sink := newNodeLocalForTest(t, fixtureKubelet(t), pods)
	if err := c.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	nodes, _, _ := sent(sink)
	n := nodes[0]
	expectAll(t, "node", []expectation{
		{"cpu_requests_cores", num(n.CpuRequestsCores), 1.4},
		{"mem_requests_bytes", num(n.MemRequestsBytes), 2 << 30},
		{"cpu_limits_cores", num(n.CpuLimitsCores), 7},
		{"mem_limits_bytes", num(n.MemLimitsBytes), 14 << 30},
		{"cpu_requests_pct", num(n.CpuRequestsPct), 40},
		{"mem_requests_pct", num(n.MemRequestsPct), 2.0 / 7 * 100},
		{"cpu_limits_pct", num(n.CpuLimitsPct), 200},
		{"mem_limits_pct", num(n.MemLimitsPct), 200},
	})
}

// An idle node runs and reserves 0; one whose pods could not be listed, an unknown amount.
func TestNodeLocal_NodeRequestsWithoutPods(t *testing.T) {
	c, sink := newNodeLocalForTest(t, fixtureKubelet(t), nil)
	if err := c.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	nodes, _, _ := sent(sink)
	expectAll(t, "idle node", []expectation{
		{"pods_running", num(nodes[0].PodsRunning), 0},
		{"pods_used_pct", num(nodes[0].PodsUsedPct), 0},
		{"cpu_requests_cores", num(nodes[0].CpuRequestsCores), 0},
		{"mem_requests_pct", num(nodes[0].MemRequestsPct), 0},
	})

	c, sink = newNodeLocalForTest(t, fixtureKubelet(t), nil)
	c.pods = func() ([]*corev1.Pod, error) { return nil, errors.New("informer not synced") }
	if err := c.Collect(context.Background()); err == nil {
		t.Fatal("the failed pod list is not reported")
	}
	nodes, _, _ = sent(sink)
	expectAll(t, "node without its pods", []expectation{
		{"pods_running", num(nodes[0].PodsRunning), -1},
		{"pods_used_pct", num(nodes[0].PodsUsedPct), -1},
		{"cpu_requests_cores", num(nodes[0].CpuRequestsCores), -1},
		{"mem_requests_bytes", num(nodes[0].MemRequestsBytes), -1},
		{"cpu_requests_pct", num(nodes[0].CpuRequestsPct), -1},
		{"mem_limits_pct", num(nodes[0].MemLimitsPct), -1},
	})
}

func TestNodeLocal_PodsAndContainers(t *testing.T) {
	c, sink := newNodeLocalForTest(t, fixtureKubelet(t), fixturePods())
	if err := c.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	_, pods, ctrs := sent(sink)
	if len(pods) != 3 || len(ctrs) != 4 {
		t.Fatalf("pods = %d containers = %d, want 3 and 4", len(pods), len(ctrs))
	}
	byPod := map[string]*ingestpb.K8SPodMetric{}
	for _, p := range pods {
		byPod[p.Pod] = p
	}
	byCtr := map[string]*ingestpb.K8SContainerMetric{}
	for _, m := range ctrs {
		byCtr[m.Container] = m
	}

	web := byPod["web-76cc5d4c56-4frqv"]
	expectAll(t, "web pod", []expectation{
		{"cpu_used_cores", num(web.CpuUsedCores), 0.001193922},
		{"mem_used_bytes", num(web.MemUsedBytes), 74338304},
		{"mem_working_set_bytes", num(web.MemWorkingSetBytes), 48033792},
		{"net_rx_bytes", num(web.NetRxBytes), 805745318},
		{"net_tx_bytes", num(web.NetTxBytes), 339988968},
		{"ephemeral_storage_used_bytes", num(web.EphemeralStorageUsedBytes), 4857856},
		{"restarts", float64(web.Restarts), 2},
		{"containers_ready", float64(web.ContainersReady), 1},
	})
	if got := web.WorkloadKind + "/" + web.WorkloadName; got != "Deployment/web" {
		t.Errorf("web workload = %s", got)
	}
	if web.ServiceNamespace != "Shop" || web.Node != fixtureNode {
		t.Errorf("web identity = project %q node %q", web.ServiceNamespace, web.Node)
	}
	// csi-node runs on the host network: no network stats of its own.
	expectAll(t, "csi pod", []expectation{{"net_rx_bytes", num(byPod["csi-node-g9bl2"].NetRxBytes), -1}})

	worker := byCtr["worker"]
	expectAll(t, "worker container", []expectation{
		{"cpu_throttled_periods", num(worker.CpuThrottledPeriods), 83},
		{"cpu_throttled_time_ns", num(worker.CpuThrottledTimeNs), 4794566000},
		{"mem_used_bytes", num(worker.MemUsedBytes), 42131456},
		{"mem_working_set_bytes", num(worker.MemWorkingSetBytes), 41824256},
		{"mem_rss_bytes", num(worker.MemRssBytes), 102400},
		{"rootfs_used_bytes", num(worker.RootfsUsedBytes), 24576},
		{"rootfs_inodes_used", num(worker.RootfsInodesUsed), 7},
		{"logs_used_bytes", num(worker.LogsUsedBytes), 0},
	})
	e := byCtr["web"]
	expectAll(t, "web container", []expectation{
		{"mem_cached_bytes", num(e.MemCachedBytes), 5857280},
		{"logs_used_bytes", num(e.LogsUsedBytes), 4784128},
		{"rootfs_used_bytes", num(e.RootfsUsedBytes), 57344},
		{"restarts", float64(e.Restarts), 2},
		{"cpu_limits_cores", num(e.CpuLimitsCores), 0.5},
		{"cpu_used_limits_pct", num(e.CpuUsedLimitsPct), num(e.CpuUsedCores) / 0.5 * 100},
		{"mem_limits_bytes", num(e.MemLimitsBytes), -1},
		{"mem_working_set_limits_pct", num(e.MemWorkingSetLimitsPct), -1},
	})
	if !e.Ready || e.State != "Running" || e.Image != "img/web" {
		t.Errorf("web container = ready %t state %s image %s", e.Ready, e.State, e.Image)
	}
	// The second container of a pod gets its own stats.
	expectAll(t, "csi-plugin container", []expectation{{"rootfs_used_bytes", num(byCtr["csi-plugin"].RootfsUsedBytes), 53248}})
}

// When the kubelet cannot be read, the pods' state still ships — phase and
// restarts drive alerts — and the error names the kubelet.
func TestNodeLocal_KubeletDownStillReportsState(t *testing.T) {
	kubelet := &fakeKubelet{summaryErr: errors.New("connection refused"), cadvisorErr: errors.New("connection refused")}
	c, sink := newNodeLocalForTest(t, kubelet, fixturePods())

	err := c.Collect(context.Background())
	if err == nil || !strings.Contains(err.Error(), "connection refused") {
		t.Fatalf("Collect err = %v, want the kubelet failure reported", err)
	}
	nodes, pods, ctrs := sent(sink)
	if len(nodes) != 1 || len(pods) != 3 || len(ctrs) != 4 {
		t.Fatalf("sent nodes %d pods %d containers %d, want 1/3/4", len(nodes), len(pods), len(ctrs))
	}
	if !nodes[0].Ready || pods[0].Phase != "Running" {
		t.Error("object state lost when the kubelet is down")
	}
	n, p, k := nodes[0], pods[0], ctrs[0]
	expectAll(t, "with the kubelet down,", []expectation{
		{"node cpu_used_cores", num(n.CpuUsedCores), -1},
		{"node cpu_used_pct", num(n.CpuUsedPct), -1},
		{"node mem_used_bytes", num(n.MemUsedBytes), -1},
		{"node mem_working_set_pct", num(n.MemWorkingSetPct), -1},
		{"node fs_used_pct", num(n.FsUsedPct), -1},
		{"node imagefs_used_pct", num(n.ImagefsUsedPct), -1},
		{"pod cpu_used_cores", num(p.CpuUsedCores), -1},
		{"pod cpu_used_limits_pct", num(p.CpuUsedLimitsPct), -1},
		{"pod cpu_limits_cores", num(p.CpuLimitsCores), 0.5},
		{"pod mem_working_set_bytes", num(p.MemWorkingSetBytes), -1},
		{"pod net_rx_bytes", num(p.NetRxBytes), -1},
		{"pod ephemeral_storage_used_bytes", num(p.EphemeralStorageUsedBytes), -1},
		{"container cpu_used_cores", num(k.CpuUsedCores), -1},
		{"container cpu_throttled_periods", num(k.CpuThrottledPeriods), -1},
		{"container mem_cached_bytes", num(k.MemCachedBytes), -1},
		{"container rootfs_used_bytes", num(k.RootfsUsedBytes), -1},
	})
}

// A kubelet that answers without some of the figures leaves only those out, and
// a measured 0 stays a 0.
func TestNodeLocal_PartialSummary(t *testing.T) {
	pod := fixturePods()[0]
	kubelet := &fakeKubelet{summary: &statsapi.Summary{
		Node: statsapi.NodeStats{
			CPU:    &statsapi.CPUStats{UsageNanoCores: new(uint64)},
			Memory: &statsapi.MemoryStats{WorkingSetBytes: new(uint64(7 << 29))},
			Fs:     &statsapi.FsStats{UsedBytes: new(uint64(10))},
		},
		Pods: []statsapi.PodStats{{
			PodRef: statsapi.PodReference{Namespace: pod.Namespace, Name: pod.Name},
			CPU:    &statsapi.CPUStats{UsageNanoCores: new(uint64)},
			Memory: &statsapi.MemoryStats{UsageBytes: new(uint64(5))},
		}},
	}}
	c, sink := newNodeLocalForTest(t, kubelet, []*corev1.Pod{pod})
	if err := c.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	nodes, pods, _ := sent(sink)
	n, p := nodes[0], pods[0]
	expectAll(t, "partial", []expectation{
		{"node cpu_used_cores", num(n.CpuUsedCores), 0},
		{"node cpu_used_pct", num(n.CpuUsedPct), 0},
		{"node mem_used_bytes", num(n.MemUsedBytes), -1},
		{"node mem_used_pct", num(n.MemUsedPct), -1},
		{"node mem_working_set_pct", num(n.MemWorkingSetPct), 50},
		{"node fs_used_bytes", num(n.FsUsedBytes), 10},
		{"node fs_used_pct without the capacity", num(n.FsUsedPct), -1},
		{"pod cpu_used_cores", num(p.CpuUsedCores), 0},
		{"pod cpu_used_limits_pct", num(p.CpuUsedLimitsPct), 0},
		{"pod mem_used_bytes", num(p.MemUsedBytes), 5},
		{"pod mem_working_set_bytes", num(p.MemWorkingSetBytes), -1},
	})
}

// Only the volumes with a claim are reported, each with what the kubelet knows.
func TestNodeLocal_Volumes(t *testing.T) {
	pod := fixturePods()[0]
	kubelet := &fakeKubelet{summary: &statsapi.Summary{Pods: []statsapi.PodStats{{
		PodRef: statsapi.PodReference{Namespace: pod.Namespace, Name: pod.Name},
		VolumeStats: []statsapi.VolumeStats{
			{Name: "tmp", FsStats: statsapi.FsStats{UsedBytes: new(uint64(1))}},
			{
				Name: "data", PVCRef: &statsapi.PVCReference{Name: "data-0", Namespace: pod.Namespace},
				FsStats: statsapi.FsStats{
					CapacityBytes: new(uint64(1000)), UsedBytes: new(uint64(250)), AvailableBytes: new(uint64(700)),
					Inodes: new(uint64(64)), InodesUsed: new(uint64(8)),
				},
			},
			{Name: "raw", PVCRef: &statsapi.PVCReference{Name: "raw-0", Namespace: pod.Namespace}},
		},
	}}}}
	c, sink := newNodeLocalForTest(t, kubelet, []*corev1.Pod{pod})
	if err := c.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	vols := sink.Messages()[0].K8sVolumes
	if len(vols) != 2 {
		t.Fatalf("volumes = %d, want the 2 with a claim", len(vols))
	}
	data, raw := vols[0], vols[1]
	if data.Pvc != "data-0" || data.Pod != pod.Name || data.Namespace != pod.Namespace ||
		data.Node != fixtureNode || data.Cluster != "test-cluster" {
		t.Errorf("volume identity = %+v", data)
	}
	expectAll(t, "volume", []expectation{
		{"capacity_bytes", num(data.CapacityBytes), 1000},
		{"used_bytes", num(data.UsedBytes), 250},
		{"available_bytes", num(data.AvailableBytes), 700},
		{"used_pct", num(data.UsedPct), 25},
		{"inodes_total", num(data.InodesTotal), 64},
		{"inodes_used", num(data.InodesUsed), 8},
		{"inodes_used_pct", num(data.InodesUsedPct), 12.5},
		{"inodes_used_pct of an unmeasured volume", num(raw.InodesUsedPct), -1},
		{"used_bytes of an unmeasured volume", num(raw.UsedBytes), -1},
		{"used_pct of an unmeasured volume", num(raw.UsedPct), -1},
	})
}

func TestNodeLocal_FinishedPodReportedOnce(t *testing.T) {
	done := fixturePod("batch", "db-nightly-29348520-x7k2p", "uid-done", controller("Job", "db-nightly-29348520"), "job")
	done.Status.Phase = corev1.PodSucceeded
	c, sink := newNodeLocalForTest(t, fixtureKubelet(t), []*corev1.Pod{done})

	for i := 0; i < 2; i++ {
		_ = c.Collect(context.Background())
	}
	_, pods, ctrs := sent(sink)
	if len(pods) != 1 || len(ctrs) != 1 {
		t.Fatalf("finished pod reported %d times (containers %d), want once", len(pods), len(ctrs))
	}
	if pods[0].WorkloadKind != "CronJob" || pods[0].WorkloadName != "db-nightly" {
		t.Errorf("job pod workload = %s/%s", pods[0].WorkloadKind, pods[0].WorkloadName)
	}
}

func TestNodeLocal_OnPodDeleteEmitsTerminal(t *testing.T) {
	c, sink := newNodeLocalForTest(t, fixtureKubelet(t), nil)
	pod := fixturePods()[0]

	c.OnPodDelete(cache.DeletedFinalStateUnknown{Key: "k", Obj: pod})

	_, pods, _ := sent(sink)
	if len(pods) != 1 || !pods[0].Terminal || pods[0].Pod != pod.Name || pods[0].Node != fixtureNode {
		t.Fatalf("terminal sample = %+v", pods)
	}
	// Often the only sample of a deleted pod in the range the reader asks for.
	kind, name := workloadFromOwner(pod)
	if pods[0].WorkloadKind != kind || pods[0].WorkloadName != name || name == "" {
		t.Errorf("terminal sample workload = %q/%q, want %q/%q", pods[0].WorkloadKind, pods[0].WorkloadName, kind, name)
	}
	// What the object says stays; only usage, which nothing measures, is absent.
	m := pods[0]
	expectAll(t, "terminal sample", []expectation{
		{"restarts", float64(m.Restarts), 2},
		{"containers_total", float64(m.ContainersTotal), 1},
		{"cpu_limits_cores", num(m.CpuLimitsCores), 0.5},
		{"cpu_used_cores", num(m.CpuUsedCores), -1},
		{"mem_used_bytes", num(m.MemUsedBytes), -1},
		{"mem_working_set_bytes", num(m.MemWorkingSetBytes), -1},
	})
	if m.QosClass != "Burstable" {
		t.Errorf("terminal sample QoS = %q", m.QosClass)
	}
}

// The node agent sees the deletion begin on the informer's update, and that
// request time — not the rewritten one the DELETE carries — decides the phase
// of the terminal sample.
func TestNodeLocal_DeletionKilledPodEndsTerminated(t *testing.T) {
	c, sink := newNodeLocalForTest(t, fixtureKubelet(t), nil)
	requested := time.Now().Add(-time.Minute)
	grace, zero := int64(30), int64(0)
	terminating := fixturePods()[0].DeepCopy()
	terminating.DeletionTimestamp = &metav1.Time{Time: requested.Add(30 * time.Second)}
	terminating.DeletionGracePeriodSeconds = &grace
	final := terminating.DeepCopy()
	final.DeletionTimestamp = &metav1.Time{Time: requested.Add(31 * time.Second)}
	final.DeletionGracePeriodSeconds = &zero
	final.Status.Phase = corev1.PodFailed
	final.Status.ContainerStatuses = []corev1.ContainerStatus{exited(137, requested.Add(30*time.Second))}

	c.OnPodUpdate(terminating)
	c.OnPodDelete(final)

	_, pods, _ := sent(sink)
	if len(pods) != 1 || !pods[0].Terminal || pods[0].Phase != "Terminated" {
		t.Fatalf("terminal sample = %+v, want phase Terminated", pods)
	}
	if got := c.base.deletions.requestedAt(final); !got.Equal(deletionRequested(final)) {
		t.Errorf("the request is still remembered after the delete: %v", got)
	}
}

// End to end through the node's informer: the deletion begins, the kubelet
// marks the pod Failed, the final delete rewrites the timestamp, and the pod
// goes. The terminal sample reads Terminated.
func TestNodeLocal_FollowsTheNodesInformer(t *testing.T) {
	requested := time.Now().Add(-time.Minute).Truncate(time.Second)
	grace, zero := int64(30), int64(0)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-abc", Namespace: "shop", UID: "u1"},
		Spec:       corev1.PodSpec{NodeName: fixtureNode, Containers: []corev1.Container{{Name: "main"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	cs := fake.NewSimpleClientset(pod)
	e := NewLogEnricher(cs, fixtureNode, "c", nil)
	c, sink := newNodeLocalForTest(t, fixtureKubelet(t), nil)
	c.Follow(e)
	defer e.Stop()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	pods := cs.CoreV1().Pods("shop")
	update := func(p *corev1.Pod) {
		t.Helper()
		if _, err := pods.Update(context.Background(), p, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}

	terminating := pod.DeepCopy()
	terminating.DeletionTimestamp = &metav1.Time{Time: requested.Add(30 * time.Second)}
	terminating.DeletionGracePeriodSeconds = &grace
	update(terminating)
	failed := terminating.DeepCopy()
	failed.Status.Phase = corev1.PodFailed
	failed.Status.ContainerStatuses = []corev1.ContainerStatus{exited(137, requested.Add(30*time.Second))}
	update(failed)
	final := failed.DeepCopy()
	final.DeletionTimestamp = &metav1.Time{Time: requested.Add(31 * time.Second)}
	final.DeletionGracePeriodSeconds = &zero
	update(final)
	if err := pods.Delete(context.Background(), pod.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, sent, _ := sent(sink); len(sent) == 1 {
			if !sent[0].Terminal || sent[0].Phase != "Terminated" {
				t.Fatalf("terminal sample = %+v, want phase Terminated", sent[0])
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("no terminal sample")
}
