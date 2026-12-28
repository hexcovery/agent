package k8s

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/safeconv"
)

// ContainerCollector reports the containers of the pods no node has taken yet;
// see PodCollector for why scheduled pods are not reported here.
type ContainerCollector struct {
	client *Client
	sink   collector.Sink
	base   metricBase
}

// NewContainerCollector creates a new container collector.
func NewContainerCollector(client *Client, sink collector.Sink, clusterID uuid.UUID) *ContainerCollector {
	return &ContainerCollector{client: client, sink: sink, base: newMetricBase(client, clusterID)}
}

// Name returns the collector name.
func (c *ContainerCollector) Name() string {
	return "k8s:container"
}

// Collect gathers the unscheduled pods' container metrics.
func (c *ContainerCollector) Collect(context.Context) error {
	pods, err := c.client.Informers.Pods.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list pods: %w", err)
	}
	timestamp := time.Now().UnixNano()
	var metrics []*ingestpb.K8SContainerMetric
	for _, pod := range unscheduled(pods) {
		for _, container := range longRunningContainers(pod) {
			metrics = append(metrics, c.base.containerMetric(pod, container, sampleTime(pod, timestamp)))
		}
	}
	c.sink.Send(&collector.Message{K8sContainers: metrics})
	return nil
}

// containerMetric builds a container's metric from its pod's API object: spec,
// status, requests and limits. Usage is the caller's to add.
func (b *metricBase) containerMetric(pod *corev1.Pod, container *corev1.Container, timestamp int64) *ingestpb.K8SContainerMetric {
	m := &ingestpb.K8SContainerMetric{
		ClusterId:         b.clusterID,
		TimestampUnixNano: timestamp,
		Cluster:           b.cluster,
		Namespace:         pod.Namespace,
		Pod:               pod.Name,
		Container:         container.Name,
		Node:              pod.Spec.NodeName,
		Image:             container.Image,
	}
	if status := containerStatus(pod, container.Name); status != nil {
		applyContainerStatus(m, status)
	}
	applyContainerResources(m, &container.Resources)
	return m
}

func containerStatus(pod *corev1.Pod, name string) *corev1.ContainerStatus {
	// A sidecar's status is among the init containers'.
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.ContainerStatuses, pod.Status.InitContainerStatuses} {
		for i := range statuses {
			if statuses[i].Name == name {
				return &statuses[i]
			}
		}
	}
	return nil
}

func applyContainerStatus(metric *ingestpb.K8SContainerMetric, status *corev1.ContainerStatus) {
	metric.Ready = status.Ready
	metric.Restarts = safeconv.U32(status.RestartCount)
	switch {
	case status.State.Running != nil:
		metric.State = "Running"
	case status.State.Waiting != nil:
		metric.State = "Waiting"
	case status.State.Terminated != nil:
		metric.State = "Terminated"
	}
	if t := status.LastTerminationState.Terminated; t != nil {
		metric.LastTerminatedReason = t.Reason
		metric.LastTerminatedExitCode = new(t.ExitCode)
	}
}

func applyContainerResources(metric *ingestpb.K8SContainerMetric, res *corev1.ResourceRequirements) {
	r := readResources(res)
	metric.CpuRequestsCores = r.cpuRequestsCores
	metric.MemRequestsBytes = r.memRequestsBytes
	metric.CpuLimitsCores = r.cpuLimitsCores
	metric.MemLimitsBytes = r.memLimitsBytes
}
