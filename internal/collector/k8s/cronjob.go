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
	"k8s.io/apimachinery/pkg/types"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/safeconv"
)

// CronJobCollector reports each CronJob and the outcome of its last run, the
// kube-state-metrics kube_cronjob_* family. The run is judged at the job
// level: the jobs share the collection timestamp in k8s_job, so the latest run
// cannot be told from there.
type CronJobCollector struct {
	client    *Client
	sink      collector.Sink
	clusterID []byte
}

// NewCronJobCollector creates a new cronjob collector.
func NewCronJobCollector(client *Client, sink collector.Sink, clusterID uuid.UUID) *CronJobCollector {
	return &CronJobCollector{client: client, sink: sink, clusterID: clusterID[:]}
}

// Name returns the collector name.
func (c *CronJobCollector) Name() string { return "k8s:cronjob" }

// Collect gathers the cronjob metrics.
func (c *CronJobCollector) Collect(context.Context) error {
	cronjobs, err := c.client.Informers.CronJobs.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list cronjobs: %w", err)
	}
	jobs, err := c.client.Informers.Jobs.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list jobs: %w", err)
	}
	last := lastFinishedJobs(jobs)
	timestamp := time.Now().UnixNano()
	metrics := make([]*ingestpb.K8SCronJobMetric, 0, len(cronjobs))
	for _, cj := range cronjobs {
		m := &ingestpb.K8SCronJobMetric{
			ClusterId:         c.clusterID,
			TimestampUnixNano: timestamp,
			Cluster:           c.client.ClusterName,
			Namespace:         cj.Namespace,
			Cronjob:           cj.Name,
			Schedule:          cj.Spec.Schedule,
			Suspend:           cj.Spec.Suspend != nil && *cj.Spec.Suspend,
			JobsActive:        safeconv.U32(len(cj.Status.Active)),
		}
		if t := cj.Status.LastScheduleTime; t != nil {
			m.LastScheduleTimeUnixNano = t.UnixNano()
		}
		if t := cj.Status.LastSuccessfulTime; t != nil {
			m.LastSuccessfulTimeUnixNano = t.UnixNano()
		}
		if run, ok := last[cj.UID]; ok {
			m.LastJob, m.LastJobCondition, m.LastJobFinishTimeUnixNano = run.name, run.status, run.finished.UnixNano()
		}
		m.Labels, m.Annotations = c.client.Meta.forObject(cj.Labels, cj.Annotations)
		metrics = append(metrics, m)
	}
	c.sink.Send(&collector.Message{K8sCronJobs: metrics})
	return nil
}

type finishedRun struct {
	name, status string
	finished     time.Time
}

// lastFinishedJobs is, per owning CronJob UID, the Job that finished last.
func lastFinishedJobs(jobs []*batchv1.Job) map[types.UID]finishedRun {
	out := map[types.UID]finishedRun{}
	for _, job := range jobs {
		owner := cronJobOwner(job)
		if owner == "" {
			continue
		}
		run, ok := jobOutcome(job)
		if !ok {
			continue
		}
		if prev, seen := out[owner]; !seen || run.finished.After(prev.finished) {
			out[owner] = run
		}
	}
	return out
}

func cronJobOwner(job *batchv1.Job) types.UID {
	for _, o := range job.OwnerReferences {
		if o.Kind == kindCronJob {
			return o.UID
		}
	}
	return ""
}

// jobOutcome is how and when the Job finished, if it has: Complete at its
// completion time, Failed when its Failed condition was set. FailureTarget and
// SuccessCriteriaMet come first, while the pods are still being stopped.
func jobOutcome(job *batchv1.Job) (finishedRun, bool) {
	for _, cond := range job.Status.Conditions {
		if cond.Status != corev1.ConditionTrue || (cond.Type != batchv1.JobComplete && cond.Type != batchv1.JobFailed) {
			continue
		}
		at := cond.LastTransitionTime.Time
		if cond.Type == batchv1.JobComplete && job.Status.CompletionTime != nil {
			at = job.Status.CompletionTime.Time
		}
		return finishedRun{name: job.Name, status: string(cond.Type), finished: at}, true
	}
	return finishedRun{}, false
}
