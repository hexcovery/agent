package k8s

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/hexcovery/agent/internal/collector/collectortest"
)

func finishedJob(cronjob types.UID, name string, condition batchv1.JobConditionType, at time.Time) *batchv1.Job {
	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "shop", OwnerReferences: []metav1.OwnerReference{
			{Kind: kindCronJob, Name: "db-nightly", UID: cronjob},
		}},
		Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{
			{Type: condition, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Time{Time: at}},
		}},
	}
}

func collectCronJobs(t *testing.T, objects ...any) []*ingestpb.K8SCronJobMetric {
	t.Helper()
	client := newTestClient()
	client.Meta = DefaultMetadataConfig()
	ctx := context.Background()
	for _, o := range objects {
		var err error
		switch o := o.(type) {
		case *batchv1.CronJob:
			_, err = client.Clientset.BatchV1().CronJobs(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
		case *batchv1.Job:
			_, err = client.Clientset.BatchV1().Jobs(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	sink := &collectortest.Sink{}
	collect(t, client, NewCronJobCollector(client, sink, uuid.New()))
	var out []*ingestpb.K8SCronJobMetric
	for _, m := range sink.Messages() {
		out = append(out, m.K8sCronJobs...)
	}
	return out
}

func nightly(uid types.UID) *batchv1.CronJob {
	suspend := false
	scheduled := metav1.NewTime(time.Date(2026, 11, 27, 3, 0, 0, 0, time.UTC))
	succeeded := metav1.NewTime(time.Date(2026, 11, 26, 3, 4, 0, 0, time.UTC))
	return &batchv1.CronJob{
		ObjectMeta: metav1.ObjectMeta{Name: "db-nightly", Namespace: "shop", UID: uid,
			Labels: map[string]string{"app.kubernetes.io/name": "backup"}},
		Spec: batchv1.CronJobSpec{Schedule: "0 3 * * *", Suspend: &suspend},
		Status: batchv1.CronJobStatus{
			Active:             []corev1.ObjectReference{{Name: "db-nightly-29922060"}},
			LastScheduleTime:   &scheduled,
			LastSuccessfulTime: &succeeded,
		},
	}
}

// The last run is the Job that finished last, not the last one created: a
// retry of an older schedule can end after a newer one.
func TestCronJobCollector_LastFinishedJob(t *testing.T) {
	uid := types.UID("cj-1")
	day := time.Date(2026, 11, 26, 3, 0, 0, 0, time.UTC)
	got := collectCronJobs(t, nightly(uid),
		finishedJob(uid, "db-nightly-29920620", batchv1.JobComplete, day.Add(-24*time.Hour)),
		finishedJob(uid, "db-nightly-29922060", batchv1.JobFailed, day.Add(5*time.Minute)),
		finishedJob("another-cronjob", "db-nightly-29923500", batchv1.JobComplete, day.Add(time.Hour)),
	)
	if len(got) != 1 {
		t.Fatalf("cronjob metrics = %d, want 1", len(got))
	}
	m := got[0]
	if m.Cronjob != "db-nightly" || m.Namespace != "shop" || m.Schedule != "0 3 * * *" || m.Suspend || m.JobsActive != 1 {
		t.Errorf("identity/spec = %+v", m)
	}
	if m.LastJob != "db-nightly-29922060" || m.LastJobCondition != "Failed" ||
		!time.Unix(0, m.LastJobFinishTimeUnixNano).Equal(day.Add(5*time.Minute)) {
		t.Errorf("last job = %s %s %v", m.LastJob, m.LastJobCondition, time.Unix(0, m.LastJobFinishTimeUnixNano))
	}
	if !time.Unix(0, m.LastScheduleTimeUnixNano).Equal(time.Date(2026, 11, 27, 3, 0, 0, 0, time.UTC)) ||
		!time.Unix(0, m.LastSuccessfulTimeUnixNano).Equal(time.Date(2026, 11, 26, 3, 4, 0, 0, time.UTC)) {
		t.Errorf("status times = %d %d", m.LastScheduleTimeUnixNano, m.LastSuccessfulTimeUnixNano)
	}
	if m.Labels["app.kubernetes.io/name"] != "backup" {
		t.Errorf("labels = %v", m.Labels)
	}
}

// A Job still running, or one that only reached FailureTarget, has not
// finished; a Complete one finishes at its completion time.
func TestCronJobCollector_OnlyFinishedJobsCount(t *testing.T) {
	uid := types.UID("cj-1")
	done := time.Date(2026, 11, 26, 3, 4, 0, 0, time.UTC)
	complete := finishedJob(uid, "db-nightly-29920620", batchv1.JobComplete, done.Add(time.Second))
	complete.Status.CompletionTime = &metav1.Time{Time: done}
	running := finishedJob(uid, "db-nightly-29922060", batchv1.JobFailureTarget, done.Add(time.Hour))
	got := collectCronJobs(t, nightly(uid), complete, running)
	if got[0].LastJob != "db-nightly-29920620" || got[0].LastJobCondition != "Complete" ||
		!time.Unix(0, got[0].LastJobFinishTimeUnixNano).Equal(done) {
		t.Errorf("last job = %s %s %v", got[0].LastJob, got[0].LastJobCondition, time.Unix(0, got[0].LastJobFinishTimeUnixNano))
	}
}

// Since Kubernetes 1.31 a Job reaches FailureTarget (SuccessCriteriaMet) while
// its pods stop, before Failed (Complete): the condition reported is the end.
func TestJobCollector_ReportsTheTerminalCondition(t *testing.T) {
	at := time.Date(2026, 11, 26, 3, 5, 0, 0, time.UTC)
	cond := func(c batchv1.JobConditionType) batchv1.JobCondition {
		return batchv1.JobCondition{Type: c, Status: corev1.ConditionTrue, LastTransitionTime: metav1.Time{Time: at}}
	}
	cases := map[string]struct {
		conditions []batchv1.JobCondition
		want       string
	}{
		"failed":             {[]batchv1.JobCondition{cond(batchv1.JobFailureTarget), cond(batchv1.JobFailed)}, "Failed"},
		"complete":           {[]batchv1.JobCondition{cond(batchv1.JobSuccessCriteriaMet), cond(batchv1.JobComplete)}, "Complete"},
		"still stopping":     {[]batchv1.JobCondition{cond(batchv1.JobFailureTarget)}, "FailureTarget"},
		"suspended":          {[]batchv1.JobCondition{cond(batchv1.JobSuspended)}, "Suspended"},
		"none true, running": {nil, ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			job := &batchv1.Job{Status: batchv1.JobStatus{Conditions: tc.conditions}}
			if got := jobCondition(job); got != tc.want {
				t.Errorf("jobCondition = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCronJobCollector_NoJobsAndSuspended(t *testing.T) {
	cj := nightly("cj-1")
	suspend := true
	cj.Spec.Suspend = &suspend
	cj.Status = batchv1.CronJobStatus{}
	got := collectCronJobs(t, cj)
	if len(got) != 1 || !got[0].Suspend || got[0].LastJob != "" || got[0].LastJobCondition != "" ||
		got[0].LastJobFinishTimeUnixNano != 0 || got[0].LastScheduleTimeUnixNano != 0 || got[0].JobsActive != 0 {
		t.Errorf("metric = %+v", got)
	}
}
