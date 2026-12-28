package k8s

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/safeconv"
)

// JobCollector collects Kubernetes job metrics.
type JobCollector struct {
	client       *Client
	sink         collector.Sink
	clusterIDBin []byte
}

// NewJobCollector creates a new job collector.
func NewJobCollector(client *Client, sink collector.Sink, clusterID uuid.UUID) *JobCollector {
	return &JobCollector{client: client, sink: sink, clusterIDBin: clusterID[:]}
}

// Name returns the collector name.
func (c *JobCollector) Name() string {
	return "k8s:job"
}

// Collect gathers job metrics.
func (c *JobCollector) Collect(context.Context) error {
	clusterID := c.clusterIDBin
	timestamp := time.Now().UnixNano()
	var metrics []*ingestpb.K8SJobMetric

	// Jobs
	jobs, err := c.client.Informers.Jobs.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list jobs: %w", err)
	}

	for _, job := range jobs {
		// Determine owner: CronJob if any.
		ownerKind := ""
		ownerName := ""
		for _, owner := range job.OwnerReferences {
			if owner.Kind == kindCronJob {
				ownerKind = kindCronJob
				ownerName = owner.Name
				break
			}
		}

		metric := &ingestpb.K8SJobMetric{
			ClusterId:         clusterID,
			TimestampUnixNano: timestamp,
			Cluster:           c.client.ClusterName,
			Namespace:         job.Namespace,
			Job:               job.Name,
			OwnerKind:         ownerKind,
			OwnerName:         ownerName,
			PodsActive:        safeconv.U32(job.Status.Active),
			PodsSucceeded:     safeconv.U32(job.Status.Succeeded),
			PodsFailed:        safeconv.U32(job.Status.Failed),
		}
		metric.Labels, metric.Annotations = c.client.Meta.forObject(job.Labels, job.Annotations)

		// Spec
		if job.Spec.Completions != nil {
			metric.Completions = new(safeconv.U32(*job.Spec.Completions))
		}
		if job.Spec.Parallelism != nil {
			metric.Parallelism = new(safeconv.U32(*job.Spec.Parallelism))
		}

		// Timing
		if job.Status.StartTime != nil {
			metric.StartTimeUnixNano = job.Status.StartTime.UnixNano()

			// A failed Job has no completion time: it ended with its Failed condition.
			end := time.Now()
			if job.Status.CompletionTime != nil {
				metric.CompletionTimeUnixNano = job.Status.CompletionTime.UnixNano()
				end = job.Status.CompletionTime.Time
			} else if run, ok := jobOutcome(job); ok {
				end = run.finished
			}
			metric.DurationSeconds = new(float32(end.Sub(job.Status.StartTime.Time).Seconds()))
		}

		metric.Condition = jobCondition(job)

		metrics = append(metrics, metric)
	}

	c.sink.Send(&collector.Message{
		K8sJobs: metrics,
	})

	return nil
}

// jobCondition is the Job's condition that holds: its end, Complete or Failed,
// once reached — since Kubernetes 1.31 SuccessCriteriaMet or FailureTarget
// holds first, while the pods stop — else the first that holds.
func jobCondition(job *batchv1.Job) string {
	if run, ok := jobOutcome(job); ok {
		return run.status
	}
	for _, cond := range job.Status.Conditions {
		if cond.Status == corev1.ConditionTrue {
			return string(cond.Type)
		}
	}
	return ""
}
