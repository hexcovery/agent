package k8s

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/safeconv"
)

// WorkloadCollector collects Kubernetes workload metrics (Deployments, StatefulSets, DaemonSets).
type WorkloadCollector struct {
	client       *Client
	sink         collector.Sink
	clusterIDBin []byte
}

// NewWorkloadCollector creates a new workload collector.
func NewWorkloadCollector(client *Client, sink collector.Sink, clusterID uuid.UUID) *WorkloadCollector {
	return &WorkloadCollector{client: client, sink: sink, clusterIDBin: clusterID[:]}
}

// Name returns the collector name.
func (c *WorkloadCollector) Name() string {
	return "k8s:workload"
}

// desiredReplicas is what the spec asks for, 1 when it does not say (the
// Kubernetes default). status.replicas counts the pods that exist instead.
func desiredReplicas(spec *int32) uint32 {
	if spec == nil {
		return 1
	}
	return safeconv.U32(*spec)
}

// Collect gathers workload metrics.
func (c *WorkloadCollector) Collect(context.Context) error {
	clusterID := c.clusterIDBin
	timestamp := time.Now().UnixNano()
	var metrics []*ingestpb.K8SWorkloadMetric

	// Deployments
	deployments, err := c.client.Informers.Deployments.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list deployments: %w", err)
	}

	for _, deploy := range deployments {
		metric := &ingestpb.K8SWorkloadMetric{
			ClusterId:           clusterID,
			TimestampUnixNano:   timestamp,
			Cluster:             c.client.ClusterName,
			Namespace:           deploy.Namespace,
			WorkloadKind:        "Deployment",
			WorkloadName:        deploy.Name,
			ReplicasDesired:     desiredReplicas(deploy.Spec.Replicas),
			ReplicasReady:       safeconv.U32(deploy.Status.ReadyReplicas),
			ReplicasAvailable:   safeconv.U32(deploy.Status.AvailableReplicas),
			ReplicasUpdated:     safeconv.U32(deploy.Status.UpdatedReplicas),
			ReplicasUnavailable: new(safeconv.U32(deploy.Status.UnavailableReplicas)),
			Generation:          safeconv.U64(deploy.Generation),
			ObservedGeneration:  safeconv.U64(deploy.Status.ObservedGeneration),
			// A condition Kubernetes does not list does not hold.
			ConditionsAvailable:   new(false),
			ConditionsProgressing: new(false),
		}
		metric.Labels, metric.Annotations = c.client.Meta.forObject(deploy.Labels, deploy.Annotations)

		for _, cond := range deploy.Status.Conditions {
			if cond.Status != corev1.ConditionTrue {
				continue
			}
			switch cond.Type {
			case appsv1.DeploymentAvailable:
				*metric.ConditionsAvailable = true
			case appsv1.DeploymentProgressing:
				*metric.ConditionsProgressing = true
			}
		}

		metrics = append(metrics, metric)
	}

	// StatefulSets
	statefulSets, err := c.client.Informers.StatefulSets.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list statefulsets: %w", err)
	}

	for _, sts := range statefulSets {
		metric := &ingestpb.K8SWorkloadMetric{
			ClusterId:          clusterID,
			TimestampUnixNano:  timestamp,
			Cluster:            c.client.ClusterName,
			Namespace:          sts.Namespace,
			WorkloadKind:       "StatefulSet",
			WorkloadName:       sts.Name,
			ReplicasDesired:    desiredReplicas(sts.Spec.Replicas),
			ReplicasReady:      safeconv.U32(sts.Status.ReadyReplicas),
			ReplicasAvailable:  safeconv.U32(sts.Status.AvailableReplicas),
			ReplicasUpdated:    safeconv.U32(sts.Status.UpdatedReplicas),
			Generation:         safeconv.U64(sts.Generation),
			ObservedGeneration: safeconv.U64(sts.Status.ObservedGeneration),
		}
		metric.Labels, metric.Annotations = c.client.Meta.forObject(sts.Labels, sts.Annotations)

		metrics = append(metrics, metric)
	}

	// DaemonSets
	daemonSets, err := c.client.Informers.DaemonSets.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list daemonsets: %w", err)
	}

	for _, ds := range daemonSets {
		metric := &ingestpb.K8SWorkloadMetric{
			ClusterId:           clusterID,
			TimestampUnixNano:   timestamp,
			Cluster:             c.client.ClusterName,
			Namespace:           ds.Namespace,
			WorkloadKind:        "DaemonSet",
			WorkloadName:        ds.Name,
			ReplicasDesired:     safeconv.U32(ds.Status.DesiredNumberScheduled),
			ReplicasReady:       safeconv.U32(ds.Status.NumberReady),
			ReplicasAvailable:   safeconv.U32(ds.Status.NumberAvailable),
			ReplicasUpdated:     safeconv.U32(ds.Status.UpdatedNumberScheduled),
			ReplicasUnavailable: new(safeconv.U32(ds.Status.DesiredNumberScheduled - ds.Status.NumberAvailable)),
			Generation:          safeconv.U64(ds.Generation),
			ObservedGeneration:  safeconv.U64(ds.Status.ObservedGeneration),
		}
		metric.Labels, metric.Annotations = c.client.Meta.forObject(ds.Labels, ds.Annotations)

		metrics = append(metrics, metric)
	}

	c.sink.Send(&collector.Message{
		K8sWorkloads: metrics,
	})

	return nil
}
