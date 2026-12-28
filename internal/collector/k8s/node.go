package k8s

import (
	ingestpb "github.com/hexcovery/api/ingest/v1"
	corev1 "k8s.io/api/core/v1"

	"github.com/hexcovery/agent/internal/safeconv"
)

// nodeObjectMetric builds a node's metric from its API object: capacity,
// allocatable, conditions, cordon. Usage is the caller's to add.
func (b *metricBase) nodeObjectMetric(node *corev1.Node, timestamp int64) *ingestpb.K8SNodeMetric {
	m := &ingestpb.K8SNodeMetric{
		ClusterId:         b.clusterID,
		TimestampUnixNano: timestamp,
		Cluster:           b.cluster,
		Node:              node.Name,
		Unschedulable:     node.Spec.Unschedulable,
	}
	m.Labels, m.Annotations = b.meta.forObject(node.Labels, node.Annotations)
	applyNodeResources(m, node)
	applyNodeConditions(m, node)
	return m
}

func applyNodeResources(metric *ingestpb.K8SNodeMetric, node *corev1.Node) {
	if cpu := node.Status.Capacity.Cpu(); cpu != nil {
		metric.CpuCapacityCores = float32(cpu.MilliValue()) / 1000.0
	}
	if mem := node.Status.Capacity.Memory(); mem != nil {
		metric.MemCapacityBytes = safeconv.U64(mem.Value())
	}
	if pods := node.Status.Capacity.Pods(); pods != nil {
		metric.PodsCapacity = safeconv.U32(pods.Value())
	}
	if eph := node.Status.Capacity.StorageEphemeral(); eph != nil {
		metric.EphemeralStorageCapacityBytes = safeconv.U64(eph.Value())
	}
	if cpu := node.Status.Allocatable.Cpu(); cpu != nil {
		metric.CpuAllocatableCores = float32(cpu.MilliValue()) / 1000.0
	}
	if mem := node.Status.Allocatable.Memory(); mem != nil {
		metric.MemAllocatableBytes = safeconv.U64(mem.Value())
	}
	if pods := node.Status.Allocatable.Pods(); pods != nil {
		metric.PodsAllocatable = safeconv.U32(pods.Value())
	}
}

func applyNodeConditions(metric *ingestpb.K8SNodeMetric, node *corev1.Node) {
	for _, cond := range node.Status.Conditions {
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		switch cond.Type {
		case corev1.NodeReady:
			metric.Ready = true
		case corev1.NodeMemoryPressure:
			metric.MemoryPressure = true
		case corev1.NodeDiskPressure:
			metric.DiskPressure = true
		case corev1.NodePIDPressure:
			metric.PidPressure = true
		case corev1.NodeNetworkUnavailable:
			metric.NetworkUnavailable = true
		}
	}
}
