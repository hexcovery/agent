package k8s

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	statsapi "k8s.io/kubelet/pkg/apis/stats/v1alpha1"

	"github.com/hexcovery/agent/internal/collector"
)

// kubeletReader is what NodeLocalCollector needs from the kubelet.
type kubeletReader interface {
	Summary(ctx context.Context) (*statsapi.Summary, error)
	Cadvisor(ctx context.Context) (map[string]cadvisorContainer, error)
}

// NodeLocalCollector is the DaemonSet's K8s collection: its own node, and the
// pods and containers scheduled on it with the volumes they mount, from the Node
// object, the node's pods and the local kubelet (the Datadog and New Relic
// shape). It is the only producer of k8s_node, k8s_volume and, for scheduled
// pods, of k8s_pod and k8s_container.
type NodeLocalCollector struct {
	client   *Client
	sink     collector.Sink
	base     metricBase
	nodeName string
	pods     func() ([]*corev1.Pod, error)
	kubelet  kubeletReader
	terminal *terminalOnce
}

// NewNodeLocalCollector wires the collector for nodeName. pods lists the pods
// scheduled on it (the log enricher's node-scoped informer).
func NewNodeLocalCollector(client *Client, sink collector.Sink, clusterID uuid.UUID, nodeName string,
	pods func() ([]*corev1.Pod, error), kubelet kubeletReader) *NodeLocalCollector {
	base := newMetricBase(client, clusterID)
	base.deletions = newDeletionRequests()
	return &NodeLocalCollector{
		client:   client,
		sink:     sink,
		base:     base,
		nodeName: nodeName,
		pods:     pods,
		kubelet:  kubelet,
		terminal: newTerminalOnce(),
	}
}

// Name returns the collector name.
func (c *NodeLocalCollector) Name() string { return "k8s:node-local" }

// Collect reports the node, its pods and their containers. A kubelet that
// cannot be read leaves the usage out but still ships the objects' state:
// phase, readiness and restarts are what the alerts read.
func (c *NodeLocalCollector) Collect(ctx context.Context) error {
	var errs []error
	timestamp := time.Now().UnixNano()

	summary, err := c.kubelet.Summary(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	cadvisor, err := c.kubelet.Cadvisor(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	pods, podsErr := c.pods()
	if podsErr != nil {
		errs = append(errs, fmt.Errorf("list this node's pods: %w", podsErr))
	}

	msg := &collector.Message{}
	node, err := c.client.Clientset.CoreV1().Nodes().Get(ctx, c.nodeName, metav1.GetOptions{})
	if err != nil {
		errs = append(errs, fmt.Errorf("read node %s: %w", c.nodeName, err))
	} else {
		nm := c.base.nodeMetric(node, summary, timestamp)
		if podsErr == nil {
			applyPods(nm, pods)
		}
		msg.K8sNodes = []*ingestpb.K8SNodeMetric{nm}
	}
	msg.K8sPods, msg.K8sContainers, msg.K8sVolumes = c.base.podMetrics(c.terminal.reportable(pods, timestamp), summary, cadvisor)
	c.sink.Send(msg)
	return errors.Join(errs...)
}

// Follow takes the updates and deletes of the node's pod informer. Call it
// before the enricher starts.
func (c *NodeLocalCollector) Follow(e *LogEnricher) {
	e.OnPodUpdate(c.OnPodUpdate)
	e.OnPodDelete(c.OnPodDelete)
}

// OnPodUpdate is the node pod informer's add and update hook: it sees a pod's
// deletion begin, with the request time the final delete will rewrite.
func (c *NodeLocalCollector) OnPodUpdate(obj any) {
	if pod, ok := obj.(*corev1.Pod); ok {
		c.base.deletions.observe(pod)
	}
}

// OnPodDelete is the node pod informer's delete hook: the terminal sample of a
// pod that ran here.
func (c *NodeLocalCollector) OnPodDelete(obj any) {
	pod := podFromDelete(obj)
	if pod == nil {
		return
	}
	c.terminal.forget(pod.UID)
	c.sink.Send(&collector.Message{K8sPods: []*ingestpb.K8SPodMetric{c.base.terminalPodMetric(pod)}})
	c.base.deletions.forget(pod.UID)
}

func (b *metricBase) nodeMetric(node *corev1.Node, summary *statsapi.Summary, timestamp int64) *ingestpb.K8SNodeMetric {
	m := b.nodeObjectMetric(node, timestamp)
	if summary == nil {
		return m
	}
	s := &summary.Node
	if s.CPU != nil {
		m.CpuUsedCores = nanoCores(s.CPU.UsageNanoCores)
		m.CpuUsedPct = pct(m.CpuUsedCores, m.CpuAllocatableCores)
	}
	if s.Memory != nil {
		m.MemUsedBytes = s.Memory.UsageBytes
		m.MemUsedPct = pct(m.MemUsedBytes, m.MemAllocatableBytes)
		m.MemWorkingSetBytes = s.Memory.WorkingSetBytes
		m.MemWorkingSetPct = pct(m.MemWorkingSetBytes, m.MemAllocatableBytes)
	}
	if fs := s.Fs; fs != nil {
		m.FsCapacityBytes, m.FsUsedBytes, m.FsAvailableBytes = fs.CapacityBytes, fs.UsedBytes, fs.AvailableBytes
		m.FsInodesTotal, m.FsInodesUsed = fs.Inodes, fs.InodesUsed
		m.FsUsedPct = pct(m.FsUsedBytes, m.GetFsCapacityBytes())
		m.FsInodesUsedPct = pct(m.FsInodesUsed, m.GetFsInodesTotal())
	}
	if s.Runtime != nil && s.Runtime.ImageFs != nil {
		fs := s.Runtime.ImageFs
		m.ImagefsCapacityBytes, m.ImagefsUsedBytes, m.ImagefsAvailableBytes = fs.CapacityBytes, fs.UsedBytes, fs.AvailableBytes
		m.ImagefsUsedPct = pct(m.ImagefsUsedBytes, m.GetImagefsCapacityBytes())
	}
	return m
}

// applyPods adds the node's running pods and what its pods reserve, each with
// its share of the node.
func applyPods(m *ingestpb.K8SNodeMetric, pods []*corev1.Pod) {
	var r reservation
	var running uint32
	for _, p := range pods {
		r.add(p)
		if p.Status.Phase == corev1.PodRunning {
			running++
		}
	}
	m.PodsRunning, m.PodsUsedPct = &running, pct(&running, m.PodsCapacity)
	m.CpuRequestsCores, m.CpuLimitsCores = &r.cpuRequestsCores, &r.cpuLimitsCores
	m.MemRequestsBytes, m.MemLimitsBytes = &r.memRequestsBytes, &r.memLimitsBytes
	m.CpuRequestsPct = pct(m.CpuRequestsCores, m.CpuAllocatableCores)
	m.CpuLimitsPct = pct(m.CpuLimitsCores, m.CpuAllocatableCores)
	m.MemRequestsPct = pct(m.MemRequestsBytes, m.MemAllocatableBytes)
	m.MemLimitsPct = pct(m.MemLimitsBytes, m.MemAllocatableBytes)
}

func (b *metricBase) podMetrics(pods []reportedPod, summary *statsapi.Summary,
	cadvisor map[string]cadvisorContainer) ([]*ingestpb.K8SPodMetric, []*ingestpb.K8SContainerMetric, []*ingestpb.K8SVolumeMetric) {
	stats := podStatsByName(summary)
	podMetrics := make([]*ingestpb.K8SPodMetric, 0, len(pods))
	var containerMetrics []*ingestpb.K8SContainerMetric
	var volumeMetrics []*ingestpb.K8SVolumeMetric
	for _, r := range pods {
		pod, timestamp := r.pod, r.at
		kind, name := workloadFromOwner(pod)
		pm := b.podMetric(pod, kind, name, timestamp)
		ps := stats[pod.Namespace+"/"+pod.Name]
		if ps != nil {
			applyPodStats(pm, ps, readPodResources(pod))
			volumeMetrics = append(volumeMetrics, b.volumeMetrics(pod, ps, timestamp)...)
		}
		podMetrics = append(podMetrics, pm)

		for _, spec := range longRunningContainers(pod) {
			cm := b.containerMetric(pod, spec, timestamp)
			if cs := containerStatsNamed(ps, spec.Name); cs != nil {
				applyContainerStats(cm, cs)
			}
			if cad, ok := cadvisor[containerKey(pod.Namespace, pod.Name, spec.Name)]; ok {
				cm.CpuThrottledPeriods = cad.throttledPeriods
				cm.CpuThrottledTimeNs = cad.throttledTimeNs
				cm.MemCachedBytes = cad.cacheBytes
			}
			containerMetrics = append(containerMetrics, cm)
		}
	}
	return podMetrics, containerMetrics, volumeMetrics
}

// volumeMetrics reports the space of the pod's volumes that have a claim; the
// others (emptyDir, ConfigMap, …) live on the node's own disk.
func (b *metricBase) volumeMetrics(pod *corev1.Pod, ps *statsapi.PodStats, timestamp int64) []*ingestpb.K8SVolumeMetric {
	var out []*ingestpb.K8SVolumeMetric
	for i := range ps.VolumeStats {
		v := &ps.VolumeStats[i]
		if v.PVCRef == nil {
			continue
		}
		m := &ingestpb.K8SVolumeMetric{
			ClusterId:         b.clusterID,
			TimestampUnixNano: timestamp,
			Cluster:           b.cluster,
			Namespace:         pod.Namespace,
			Pod:               pod.Name,
			Node:              pod.Spec.NodeName,
			Pvc:               v.PVCRef.Name,
			CapacityBytes:     v.CapacityBytes,
			UsedBytes:         v.UsedBytes,
			AvailableBytes:    v.AvailableBytes,
			InodesTotal:       v.Inodes,
			InodesUsed:        v.InodesUsed,
		}
		m.UsedPct = pct(m.UsedBytes, m.GetCapacityBytes())
		m.InodesUsedPct = pct(m.InodesUsed, m.GetInodesTotal())
		out = append(out, m)
	}
	return out
}

func podStatsByName(summary *statsapi.Summary) map[string]*statsapi.PodStats {
	out := map[string]*statsapi.PodStats{}
	if summary == nil {
		return out
	}
	for i := range summary.Pods {
		p := &summary.Pods[i]
		out[p.PodRef.Namespace+"/"+p.PodRef.Name] = p
	}
	return out
}

func containerStatsNamed(ps *statsapi.PodStats, name string) *statsapi.ContainerStats {
	if ps == nil {
		return nil
	}
	for i := range ps.Containers {
		if ps.Containers[i].Name == name {
			return &ps.Containers[i]
		}
	}
	return nil
}

func applyPodStats(m *ingestpb.K8SPodMetric, ps *statsapi.PodStats, r podResources) {
	if ps.CPU != nil {
		m.CpuUsedCores = nanoCores(ps.CPU.UsageNanoCores)
	}
	if ps.Memory != nil {
		m.MemUsedBytes = ps.Memory.UsageBytes
		m.MemWorkingSetBytes = ps.Memory.WorkingSetBytes
	}
	if r.cpuLimited {
		m.CpuUsedLimitsPct = pct(m.CpuUsedCores, m.GetCpuLimitsCores())
	}
	if r.memLimited {
		m.MemUsedLimitsPct = pct(m.MemUsedBytes, m.GetMemLimitsBytes())
		m.MemWorkingSetLimitsPct = pct(m.MemWorkingSetBytes, m.GetMemLimitsBytes())
	}
	if ps.Network != nil {
		m.NetRxBytes, m.NetTxBytes = ps.Network.RxBytes, ps.Network.TxBytes
		m.NetRxErrors, m.NetTxErrors = ps.Network.RxErrors, ps.Network.TxErrors
	}
	if ps.EphemeralStorage != nil {
		m.EphemeralStorageUsedBytes = ps.EphemeralStorage.UsedBytes
	}
}

func applyContainerStats(m *ingestpb.K8SContainerMetric, cs *statsapi.ContainerStats) {
	if cs.CPU != nil {
		m.CpuUsedCores = nanoCores(cs.CPU.UsageNanoCores)
		m.CpuUsedLimitsPct = pct(m.CpuUsedCores, m.GetCpuLimitsCores())
	}
	if cs.Memory != nil {
		m.MemUsedBytes = cs.Memory.UsageBytes
		m.MemUsedLimitsPct = pct(m.MemUsedBytes, m.GetMemLimitsBytes())
		m.MemWorkingSetBytes = cs.Memory.WorkingSetBytes
		m.MemWorkingSetLimitsPct = pct(m.MemWorkingSetBytes, m.GetMemLimitsBytes())
		m.MemRssBytes = cs.Memory.RSSBytes
	}
	if cs.Swap != nil {
		m.MemSwapBytes = cs.Swap.SwapUsageBytes
	}
	if cs.Rootfs != nil {
		m.RootfsUsedBytes = cs.Rootfs.UsedBytes
		m.RootfsInodesUsed = cs.Rootfs.InodesUsed
	}
	if cs.Logs != nil {
		m.LogsUsedBytes = cs.Logs.UsedBytes
	}
}
