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

// PVCCollector collects Kubernetes PersistentVolumeClaim metrics. How full a
// claim's volume is comes from the node that mounts it (k8s_volume).
type PVCCollector struct {
	client       *Client
	sink         collector.Sink
	clusterIDBin []byte
}

// NewPVCCollector creates a new PVC collector.
func NewPVCCollector(client *Client, sink collector.Sink, clusterID uuid.UUID) *PVCCollector {
	return &PVCCollector{client: client, sink: sink, clusterIDBin: clusterID[:]}
}

// Name returns the collector name.
func (c *PVCCollector) Name() string {
	return "k8s:pvc"
}

// Collect gathers PVC metrics.
func (c *PVCCollector) Collect(context.Context) error {
	pvcs, err := c.client.Informers.PVCs.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list pvcs: %w", err)
	}

	clusterID := c.clusterIDBin
	timestamp := time.Now().UnixNano()
	metrics := make([]*ingestpb.K8SPVCMetric, 0, len(pvcs))

	for _, pvc := range pvcs {
		storageClass := ""
		if pvc.Spec.StorageClassName != nil {
			storageClass = *pvc.Spec.StorageClassName
		}

		metric := &ingestpb.K8SPVCMetric{
			ClusterId:         clusterID,
			TimestampUnixNano: timestamp,
			Cluster:           c.client.ClusterName,
			Namespace:         pvc.Namespace,
			Pvc:               pvc.Name,
			Pv:                pvc.Spec.VolumeName,
			StorageClass:      storageClass,
			Phase:             string(pvc.Status.Phase),
		}
		metric.Labels, metric.Annotations = c.client.Meta.forObject(pvc.Labels, pvc.Annotations)

		// Status.Capacity is the bound volume's; the claim's own request may be smaller.
		if size, ok := pvc.Status.Capacity[corev1.ResourceStorage]; ok {
			metric.CapacityBytes = new(safeconv.U64(size.Value()))
		}

		metrics = append(metrics, metric)
	}

	c.sink.Send(&collector.Message{
		K8sPVCs: metrics,
	})

	return nil
}
