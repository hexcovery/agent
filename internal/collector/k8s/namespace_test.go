package k8s

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"
	metricsfake "k8s.io/metrics/pkg/client/clientset/versioned/fake"

	"github.com/hexcovery/agent/internal/collector/collectortest"
)

// podMetricsFixture: two pods in "shop" (three containers, 1 core and 200Mi
// in total) and one in "other" (1 core, no memory).
func podMetricsFixture() []metricsv1beta1.PodMetrics {
	usage := func(cpu, mem string) corev1.ResourceList {
		rl := corev1.ResourceList{}
		if cpu != "" {
			rl[corev1.ResourceCPU] = resource.MustParse(cpu)
		}
		if mem != "" {
			rl[corev1.ResourceMemory] = resource.MustParse(mem)
		}
		return rl
	}
	return []metricsv1beta1.PodMetrics{
		{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "a"},
			Containers: []metricsv1beta1.ContainerMetrics{
				{Name: "c1", Usage: usage("250m", "100Mi")},
				{Name: "c2", Usage: usage("750m", "")},
			},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Namespace: "shop", Name: "b"},
			Containers: []metricsv1beta1.ContainerMetrics{{Name: "c", Usage: usage("", "100Mi")}},
		},
		{
			ObjectMeta: metav1.ObjectMeta{Namespace: "other", Name: "z"},
			Containers: []metricsv1beta1.ContainerMetrics{{Name: "c", Usage: usage("1", "")}},
		},
	}
}

func TestNamespaceUsage(t *testing.T) {
	usage := namespaceUsage(podMetricsFixture())
	if len(usage) != 2 {
		t.Fatalf("len(usage) = %d, want 2", len(usage))
	}
	if shop := usage["shop"]; shop.cpuCores != 1 || shop.memBytes != 200<<20 {
		t.Errorf("shop = %+v, want 1 core / %d bytes", shop, 200<<20)
	}
	if other := usage["other"]; other.cpuCores != 1 || other.memBytes != 0 {
		t.Errorf("other = %+v, want 1 core / 0 bytes", other)
	}
}

func TestNsStatAdd(t *testing.T) {
	pod := func(phase corev1.PodPhase, containers int) *corev1.Pod {
		p := &corev1.Pod{Status: corev1.PodStatus{Phase: phase}}
		for i := 0; i < containers; i++ {
			p.Spec.Containers = append(p.Spec.Containers, corev1.Container{})
		}
		return p
	}
	running := pod(corev1.PodRunning, 2)
	running.Spec.Containers[0].Name, running.Spec.Containers[1].Name = "a", "b"
	running.Spec.Containers[0].Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("64Mi")},
		Limits:   corev1.ResourceList{corev1.ResourceCPU: resource.MustParse("500m"), corev1.ResourceMemory: resource.MustParse("128Mi")},
	}
	up := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	running.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "a", RestartCount: 2, State: up}, {Name: "b", RestartCount: 3}}
	running.Status.InitContainerStatuses = []corev1.ContainerStatus{{RestartCount: 4}}
	finished := pod(corev1.PodSucceeded, 1) // reserves nothing any more
	finished.Spec.Containers[0].Resources = running.Spec.Containers[0].Resources

	s := &nsStat{}
	for _, p := range []*corev1.Pod{
		running, pod(corev1.PodPending, 1), finished, pod(corev1.PodFailed, 1), pod(corev1.PodPhase("Unknown"), 1),
	} {
		s.add(p)
	}

	metric := &ingestpb.K8SNamespaceMetric{}
	s.applyTo(metric)
	checks := []struct {
		name      string
		got, want any
	}{
		{"PodsRunning", metric.PodsRunning, uint32(1)},
		{"PodsPending", metric.PodsPending, uint32(1)},
		{"PodsSucceeded", metric.PodsSucceeded, uint32(1)},
		{"PodsFailed", metric.PodsFailed, uint32(1)},
		{"PodsTotal", metric.PodsTotal, uint32(4)}, // the Unknown pod is in no phase bucket
		{"ContainersTotal", metric.ContainersTotal, uint32(6)},
		{"ContainersRunning", metric.ContainersRunning, uint32(1)},
		{"Restarts", metric.Restarts, uint32(9)},
		{"CpuRequestsCores", metric.CpuRequestsCores, float32(0.25)},
		{"MemRequestsBytes", metric.MemRequestsBytes, uint64(64 << 20)},
		{"CpuLimitsCores", metric.CpuLimitsCores, float32(0.5)},
		{"MemLimitsBytes", metric.MemLimitsBytes, uint64(128 << 20)},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}

func TestNamespacePodStats(t *testing.T) {
	pods := []*corev1.Pod{
		{ObjectMeta: metav1.ObjectMeta{Namespace: "shop"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "shop"}, Status: corev1.PodStatus{Phase: corev1.PodFailed}},
		{ObjectMeta: metav1.ObjectMeta{Namespace: "other"}, Status: corev1.PodStatus{Phase: corev1.PodRunning}},
	}
	stats := namespacePodStats(pods)
	if len(stats) != 2 {
		t.Fatalf("len(stats) = %d, want 2", len(stats))
	}
	if s := stats["shop"]; s.running != 1 || s.failed != 1 {
		t.Errorf("shop = %+v, want 1 running / 1 failed", s)
	}
	if s := stats["other"]; s.running != 1 || s.failed != 0 {
		t.Errorf("other = %+v, want 1 running / 0 failed", s)
	}
}

// A pod a rollout killed is being deleted, not failing: no namespace counts it
// as failed.
func TestNsStatAdd_DeletionIsNotAFailure(t *testing.T) {
	grace := int64(30)
	at := time.Now()
	killed := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{DeletionTimestamp: &metav1.Time{Time: at}, DeletionGracePeriodSeconds: &grace},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{exited(137, at)}},
	}
	s := &nsStat{}
	s.add(killed)
	metric := &ingestpb.K8SNamespaceMetric{}
	s.applyTo(metric)
	if metric.PodsFailed != 0 || metric.PodsTotal != 0 {
		t.Errorf("failed = %d, total = %d; want a deleted pod in neither", metric.PodsFailed, metric.PodsTotal)
	}
}

func nodeOffering(name, cpu, mem string) *corev1.Node {
	n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Allocatable: corev1.ResourceList{}}}
	if cpu != "" {
		n.Status.Allocatable[corev1.ResourceCPU] = resource.MustParse(cpu)
	}
	if mem != "" {
		n.Status.Allocatable[corev1.ResourceMemory] = resource.MustParse(mem)
	}
	return n
}

func TestClusterAllocatable(t *testing.T) {
	got := clusterAllocatable([]*corev1.Node{nodeOffering("a", "1500m", "1Gi"), nodeOffering("b", "2500m", "3Gi")})
	if got.cpuCores != 4 || got.memBytes != 4<<30 {
		t.Errorf("allocatable = %+v, want 4 cores and 4 GiB", got)
	}
	// One node without a figure: the total of that resource is not known.
	got = clusterAllocatable([]*corev1.Node{nodeOffering("a", "1500m", "1Gi"), nodeOffering("b", "2500m", "")})
	if got.cpuCores != 4 || got.memBytes != 0 {
		t.Errorf("allocatable = %+v, want 4 cores and no memory", got)
	}
	if got = clusterAllocatable(nil); got != (allocatable{}) {
		t.Errorf("allocatable of no nodes = %+v, want none", got)
	}
}

// collectShop collects a cluster whose namespace "shop" has one pod reserving 1
// core and 1 GiB, with the given nodes and metrics-server's answer.
func collectShop(t *testing.T, usage []metricsv1beta1.PodMetrics, nodes ...*corev1.Node) *ingestpb.K8SNamespaceMetric {
	t.Helper()
	ctx := context.Background()
	client := newTestClient()
	metrics := metricsfake.NewSimpleClientset()
	metrics.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, &metricsv1beta1.PodMetricsList{Items: usage}, nil
	})
	client.MetricsClient = metrics
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: "shop"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{container("1", "1Gi", "2", "2Gi")}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if _, err := client.Clientset.CoreV1().Pods("shop").Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "shop"}}
	if _, err := client.Clientset.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, n := range nodes {
		if _, err := client.Clientset.CoreV1().Nodes().Create(ctx, n, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	sink := &collectortest.Sink{}
	collect(t, client, NewNamespaceCollector(client, sink, uuid.New()))
	return sink.Messages()[0].K8sNamespaces[0]
}

func TestNamespaceCollector_ShareOfTheCluster(t *testing.T) {
	m := collectShop(t, podMetricsFixture(), nodeOffering("a", "4", "4Gi"), nodeOffering("b", "4", "4Gi"))
	expectAll(t, "namespace", []expectation{
		{"cpu_used_cores", num(m.CpuUsedCores), 1},
		{"mem_working_set_bytes", num(m.MemWorkingSetBytes), 200 << 20},
		{"cpu_requests_pct", num(m.CpuRequestsPct), 12.5},
		{"mem_requests_pct", num(m.MemRequestsPct), 12.5},
		{"cpu_limits_pct", num(m.CpuLimitsPct), 25},
		{"mem_limits_pct", num(m.MemLimitsPct), 25},
		{"cpu_used_pct", num(m.CpuUsedPct), 12.5},
		{"mem_working_set_pct", num(m.MemWorkingSetPct), 200.0 / 8192 * 100},
	})
}

func TestNamespaceCollector_UnknownIsAbsent(t *testing.T) {
	m := collectShop(t, nil, nodeOffering("a", "4", "4Gi"))
	expectAll(t, "without metrics-server,", []expectation{
		{"cpu_used_cores", num(m.CpuUsedCores), -1},
		{"mem_working_set_bytes", num(m.MemWorkingSetBytes), -1},
		{"cpu_used_pct", num(m.CpuUsedPct), -1},
		{"mem_working_set_pct", num(m.MemWorkingSetPct), -1},
		{"cpu_requests_pct", num(m.CpuRequestsPct), 25},
	})
	m = collectShop(t, podMetricsFixture())
	expectAll(t, "without nodes,", []expectation{
		{"cpu_used_cores", num(m.CpuUsedCores), 1},
		{"cpu_requests_pct", num(m.CpuRequestsPct), -1},
		{"mem_limits_pct", num(m.MemLimitsPct), -1},
		{"mem_working_set_pct", num(m.MemWorkingSetPct), -1},
	})
}
