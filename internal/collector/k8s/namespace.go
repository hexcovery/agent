package k8s

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	metricsv1beta1 "k8s.io/metrics/pkg/apis/metrics/v1beta1"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/safeconv"
)

// NamespaceCollector collects Kubernetes namespace metrics.
type NamespaceCollector struct {
	client       *Client
	sink         collector.Sink
	clusterIDBin []byte
}

// NewNamespaceCollector creates a new namespace collector.
func NewNamespaceCollector(client *Client, sink collector.Sink, clusterID uuid.UUID) *NamespaceCollector {
	return &NamespaceCollector{client: client, sink: sink, clusterIDBin: clusterID[:]}
}

// Name returns the collector name.
func (c *NamespaceCollector) Name() string {
	return "k8s:namespace"
}

// Collect gathers namespace metrics.
func (c *NamespaceCollector) Collect(ctx context.Context) error {
	namespaces, err := c.client.Informers.Namespaces.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list namespaces: %w", err)
	}
	pods, err := c.client.Informers.Pods.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list pods: %w", err)
	}
	nodes, err := c.client.Informers.Nodes.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}
	cluster := clusterAllocatable(nodes)
	usage := namespaceUsage(c.podMetrics(ctx))
	stats := namespacePodStats(pods)

	timestamp := time.Now().UnixNano()
	metrics := make([]*ingestpb.K8SNamespaceMetric, 0, len(namespaces))
	for _, ns := range namespaces {
		metric := &ingestpb.K8SNamespaceMetric{
			ClusterId:         c.clusterIDBin,
			TimestampUnixNano: timestamp,
			Cluster:           c.client.ClusterName,
			Namespace:         ns.Name,
		}
		metric.Labels, metric.Annotations = c.client.Meta.forObject(ns.Labels, ns.Annotations)
		if s, ok := stats[ns.Name]; ok {
			s.applyTo(metric)
		}
		if u, ok := usage[ns.Name]; ok {
			metric.CpuUsedCores = &u.cpuCores
			metric.MemWorkingSetBytes = &u.memBytes
		}
		metric.CpuRequestsPct = pct(&metric.CpuRequestsCores, cluster.cpuCores)
		metric.MemRequestsPct = pct(&metric.MemRequestsBytes, cluster.memBytes)
		metric.CpuLimitsPct = pct(&metric.CpuLimitsCores, cluster.cpuCores)
		metric.MemLimitsPct = pct(&metric.MemLimitsBytes, cluster.memBytes)
		metric.CpuUsedPct = pct(metric.CpuUsedCores, cluster.cpuCores)
		metric.MemWorkingSetPct = pct(metric.MemWorkingSetBytes, cluster.memBytes)
		metrics = append(metrics, metric)
	}

	c.sink.Send(&collector.Message{K8sNamespaces: metrics})
	return nil
}

// podMetrics is the usage of every pod as metrics-server has it, none where it
// is not installed or does not answer: the namespaces go out without their usage.
func (c *NamespaceCollector) podMetrics(ctx context.Context) []metricsv1beta1.PodMetrics {
	list, err := c.client.MetricsClient.MetricsV1beta1().PodMetricses(c.client.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil
	}
	return list.Items
}

// allocatable is what the cluster's nodes offer to pods, 0 when not known.
type allocatable struct {
	cpuCores float64
	memBytes uint64
}

// clusterAllocatable sums the nodes' allocatable. A node that does not report
// one makes the total unknown: a share of a part of the cluster would read high.
func clusterAllocatable(nodes []*corev1.Node) allocatable {
	var cpu float64
	var mem uint64
	cpuKnown, memKnown := true, true
	for _, n := range nodes {
		c, m := quantityCores(n.Status.Allocatable), quantityBytes(n.Status.Allocatable)
		if c == nil {
			cpuKnown = false
		} else {
			cpu += float64(*c)
		}
		if m == nil {
			memKnown = false
		} else {
			mem += *m
		}
	}
	var total allocatable
	if cpuKnown {
		total.cpuCores = cpu
	}
	if memKnown {
		total.memBytes = mem
	}
	return total
}

// resourceUsage is a CPU/memory usage pair summed from metrics-server data, whose
// memory is the working set.
type resourceUsage struct {
	cpuCores float32
	memBytes uint64
}

// namespaceUsage sums the container usage of every pod by namespace.
func namespaceUsage(podMetrics []metricsv1beta1.PodMetrics) map[string]resourceUsage {
	usage := make(map[string]resourceUsage)
	for i := range podMetrics {
		pm := &podMetrics[i]
		u := usage[pm.Namespace]
		for j := range pm.Containers {
			if cpu := pm.Containers[j].Usage.Cpu(); cpu != nil {
				u.cpuCores += float32(cpu.MilliValue()) / 1000.0
			}
			if mem := pm.Containers[j].Usage.Memory(); mem != nil {
				u.memBytes += safeconv.U64(mem.Value())
			}
		}
		usage[pm.Namespace] = u
	}
	return usage
}

// nsStat aggregates a namespace's pods: phase counts, containers, restarts and
// what they reserve.
type nsStat struct {
	running, pending, succeeded, failed uint32
	containers, containersRunning       uint32
	restarts                            uint32
	reserved                            reservation
}

func (s *nsStat) add(pod *corev1.Pod) {
	switch corev1.PodPhase(podPhase(pod, deletionRequested(pod))) {
	case corev1.PodRunning:
		s.running++
	case corev1.PodPending:
		s.pending++
	case corev1.PodSucceeded:
		s.succeeded++
	case corev1.PodFailed:
		s.failed++
	}
	s.restarts += getTotalRestarts(pod)
	for _, c := range longRunningContainers(pod) {
		s.containers++
		if status := containerStatus(pod, c.Name); status != nil && status.State.Running != nil {
			s.containersRunning++
		}
	}
	s.reserved.add(pod)
}

func (s *nsStat) applyTo(metric *ingestpb.K8SNamespaceMetric) {
	metric.PodsRunning = s.running
	metric.PodsPending = s.pending
	metric.PodsSucceeded = s.succeeded
	metric.PodsFailed = s.failed
	metric.PodsTotal = s.running + s.pending + s.succeeded + s.failed
	metric.ContainersTotal = s.containers
	metric.ContainersRunning = s.containersRunning
	metric.CpuRequestsCores = s.reserved.cpuRequestsCores
	metric.MemRequestsBytes = s.reserved.memRequestsBytes
	metric.CpuLimitsCores = s.reserved.cpuLimitsCores
	metric.MemLimitsBytes = s.reserved.memLimitsBytes
	metric.Restarts = s.restarts
}

func namespacePodStats(pods []*corev1.Pod) map[string]*nsStat {
	stats := make(map[string]*nsStat)
	for _, pod := range pods {
		s, ok := stats[pod.Namespace]
		if !ok {
			s = &nsStat{}
			stats[pod.Namespace] = s
		}
		s.add(pod)
	}
	return stats
}
