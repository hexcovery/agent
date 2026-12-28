package k8s

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/safeconv"
)

// HPACollector collects Kubernetes HorizontalPodAutoscaler metrics.
type HPACollector struct {
	client       *Client
	sink         collector.Sink
	clusterIDBin []byte
}

// NewHPACollector creates a new HPA collector.
func NewHPACollector(client *Client, sink collector.Sink, clusterID uuid.UUID) *HPACollector {
	return &HPACollector{client: client, sink: sink, clusterIDBin: clusterID[:]}
}

// Name returns the collector name.
func (c *HPACollector) Name() string {
	return "k8s:hpa"
}

// Collect gathers HPA metrics.
func (c *HPACollector) Collect(context.Context) error {
	hpas, err := c.client.Informers.HPAs.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list hpas: %w", err)
	}

	timestamp := time.Now().UnixNano()
	var metrics []*ingestpb.K8SHPAMetric
	for _, hpa := range hpas {
		metric := &ingestpb.K8SHPAMetric{
			ClusterId:         c.clusterIDBin,
			TimestampUnixNano: timestamp,
			Cluster:           c.client.ClusterName,
			Namespace:         hpa.Namespace,
			Hpa:               hpa.Name,
			TargetKind:        hpa.Spec.ScaleTargetRef.Kind,
			TargetName:        hpa.Spec.ScaleTargetRef.Name,
			ReplicasMin:       1,
			ReplicasMax:       safeconv.U32(hpa.Spec.MaxReplicas),
			ReplicasCurrent:   safeconv.U32(hpa.Status.CurrentReplicas),
			ReplicasDesired:   safeconv.U32(hpa.Status.DesiredReplicas),
		}
		metric.Labels, metric.Annotations = c.client.Meta.forObject(hpa.Labels, hpa.Annotations)
		if hpa.Spec.MinReplicas != nil {
			metric.ReplicasMin = safeconv.U32(*hpa.Spec.MinReplicas)
		}
		metric.CpuCurrentPct, metric.MemCurrentPct = hpaCurrentUtilization(hpa)
		metric.CpuTargetPct, metric.MemTargetPct = hpaTargetUtilization(hpa)
		applyHPAConditions(metric, hpa)
		if hpa.Status.LastScaleTime != nil {
			metric.LastScaleTimeUnixNano = hpa.Status.LastScaleTime.UnixNano()
		}
		metrics = append(metrics, metric)
	}

	c.sink.Send(&collector.Message{K8sHPAs: metrics})
	return nil
}

// hpaCurrentUtilization returns the observed CPU and memory average
// utilization (%) from the resource-type metrics, nil when not reported.
func hpaCurrentUtilization(hpa *autoscalingv2.HorizontalPodAutoscaler) (cpu, mem *uint32) {
	for i := range hpa.Status.CurrentMetrics {
		m := &hpa.Status.CurrentMetrics[i]
		if m.Type != autoscalingv2.ResourceMetricSourceType || m.Resource == nil || m.Resource.Current.AverageUtilization == nil {
			continue
		}
		switch m.Resource.Name {
		case corev1.ResourceCPU:
			cpu = new(safeconv.U32(*m.Resource.Current.AverageUtilization))
		case corev1.ResourceMemory:
			mem = new(safeconv.U32(*m.Resource.Current.AverageUtilization))
		}
	}
	return cpu, mem
}

// hpaTargetUtilization returns the configured CPU and memory average
// utilization targets (%), nil when the resource has no such target.
func hpaTargetUtilization(hpa *autoscalingv2.HorizontalPodAutoscaler) (cpu, mem *uint32) {
	for i := range hpa.Spec.Metrics {
		m := &hpa.Spec.Metrics[i]
		if m.Type != autoscalingv2.ResourceMetricSourceType || m.Resource == nil || m.Resource.Target.AverageUtilization == nil {
			continue
		}
		switch m.Resource.Name {
		case corev1.ResourceCPU:
			cpu = new(safeconv.U32(*m.Resource.Target.AverageUtilization))
		case corev1.ResourceMemory:
			mem = new(safeconv.U32(*m.Resource.Target.AverageUtilization))
		}
	}
	return cpu, mem
}

func applyHPAConditions(metric *ingestpb.K8SHPAMetric, hpa *autoscalingv2.HorizontalPodAutoscaler) {
	for i := range hpa.Status.Conditions {
		cond := &hpa.Status.Conditions[i]
		if cond.Status != corev1.ConditionTrue {
			continue
		}
		switch cond.Type {
		case autoscalingv2.ScalingActive:
			metric.ScalingActive = true
		case autoscalingv2.ScalingLimited:
			metric.ScalingLimited = true
		}
	}
}
