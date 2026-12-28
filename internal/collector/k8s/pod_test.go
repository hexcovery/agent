package k8s

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/hexcovery/agent/internal/collector/collectortest"
)

// The cluster agent reports only what no node agent can see: pods and
// containers not bound to a node. Each pod has one producer at a time.
func TestClusterCollectors_ReportOnlyUnscheduledPods(t *testing.T) {
	client := newTestClient()
	pending := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "pending", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
	scheduled := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "running", Namespace: "default"},
		Spec:       corev1.PodSpec{NodeName: "n1", Containers: []corev1.Container{{Name: "app"}}},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	for _, p := range []*corev1.Pod{pending, scheduled} {
		if _, err := client.Clientset.CoreV1().Pods("default").Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	sink := &collectortest.Sink{}
	collect(t, client, NewPodCollector(client, sink, uuid.New()))
	collect(t, client, NewContainerCollector(client, sink, uuid.New()))
	_, pods, ctrs := sent(sink)
	if len(pods) != 1 || pods[0].Pod != "pending" {
		t.Errorf("pods = %v, want only the unscheduled one", pods)
	}
	if len(ctrs) != 1 || ctrs[0].Pod != "pending" {
		t.Errorf("containers = %v, want only the unscheduled pod's", ctrs)
	}
}

func TestPodCollector_OnPodDelete_LeavesScheduledPodsToTheirNode(t *testing.T) {
	sink := &collectortest.Sink{}
	pc := NewPodCollector(newTestClient(), sink, uuid.New())

	pc.OnPodDelete(&corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"},
		Spec:       corev1.PodSpec{NodeName: "n1"},
	})

	if len(sink.Messages()) != 0 {
		t.Fatalf("the cluster agent reported a scheduled pod's delete: %v", sink.Messages())
	}
}

func exited(code int32, at time.Time) corev1.ContainerStatus {
	return corev1.ContainerStatus{State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: code, FinishedAt: metav1.Time{Time: at}},
	}}
}

// A container killed because its pod was deleted ends the pod Failed: the
// rollout's SIGTERM, then SIGKILL after the grace period. That is a deletion,
// not a failure, and must not read as one.
func TestPodPhase_DeletionIsNotAFailure(t *testing.T) {
	requested := time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC)
	grace := int64(30)
	deleting := func(phase corev1.PodPhase, finished ...time.Time) *corev1.Pod {
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				DeletionTimestamp:          &metav1.Time{Time: requested.Add(30 * time.Second)},
				DeletionGracePeriodSeconds: &grace,
			},
			Status: corev1.PodStatus{Phase: phase},
		}
		for _, f := range finished {
			p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, exited(137, f))
		}
		return p
	}
	killed := requested.Add(30 * time.Second)
	withInit := func(p *corev1.Pod, exit int32) *corev1.Pod {
		p.Status.InitContainerStatuses = []corev1.ContainerStatus{exited(exit, requested.Add(-time.Hour))}
		return p
	}

	cases := []struct {
		name string
		pod  *corev1.Pod
		want string
	}{
		{"killed by its deletion", deleting(corev1.PodFailed, killed), "Terminated"},
		{"stopped at the deletion request", deleting(corev1.PodFailed, requested), "Terminated"},
		{"deleted before any container ran", deleting(corev1.PodFailed), "Terminated"},
		{"failed before it was deleted", deleting(corev1.PodFailed, requested.Add(-time.Minute)), "Failed"},
		{"one container failed before the deletion", deleting(corev1.PodFailed, killed, requested.Add(-time.Second)), "Failed"},
		{"init container completed long before", withInit(deleting(corev1.PodFailed, killed), 0), "Terminated"},
		{"init container failed before the deletion", withInit(deleting(corev1.PodFailed), 1), "Failed"},
		{"succeeded and deleted", deleting(corev1.PodSucceeded, requested.Add(-time.Minute)), "Succeeded"},
		{"running while it shuts down", deleting(corev1.PodRunning), "Running"},
		{"failed, not deleted", &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed}}, "Failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := podPhase(tc.pod, deletionRequested(tc.pod)); got != tc.want {
				t.Errorf("podPhase = %q, want %q", got, tc.want)
			}
		})
	}
}

// Both the periodic sample and the delete's terminal sample carry it: the pod
// reads Failed for an instant between SIGKILL and its removal.
func TestPodMetrics_ReportADeletionAsTerminated(t *testing.T) {
	grace := int64(30)
	at := time.Now().Add(-time.Minute)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "web-abc", Namespace: "shop",
			DeletionTimestamp:          &metav1.Time{Time: at.Add(30 * time.Second)},
			DeletionGracePeriodSeconds: &grace,
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed,
			ContainerStatuses: []corev1.ContainerStatus{exited(137, at.Add(30*time.Second))}},
	}
	b := metricBase{}
	if got := b.podMetric(pod, "", "", time.Now().UnixNano()).Phase; got != "Terminated" {
		t.Errorf("periodic sample phase = %q, want Terminated", got)
	}
	if got := b.terminalPodMetric(pod).Phase; got != "Terminated" {
		t.Errorf("terminal sample phase = %q, want Terminated", got)
	}
}

func TestTerminalTime(t *testing.T) {
	now := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	finished := now.Add(-4 * 24 * time.Hour)
	condition := func(at time.Time) corev1.PodCondition {
		return corev1.PodCondition{Type: corev1.PodReady, LastTransitionTime: metav1.Time{Time: at}}
	}
	cases := []struct {
		name   string
		status corev1.PodStatus
		want   time.Time
	}{
		{"the last container to finish", corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			exited(1, finished.Add(-time.Minute)), exited(0, finished)}}, finished},
		{"an init container that failed", corev1.PodStatus{InitContainerStatuses: []corev1.ContainerStatus{
			exited(1, finished)}}, finished},
		{"no container finished: the last condition", corev1.PodStatus{Conditions: []corev1.PodCondition{
			condition(finished.Add(-time.Hour)), condition(finished)}}, finished},
		{"nothing to go by: the observation", corev1.PodStatus{}, now},
		{"a clock ahead of ours is clamped", corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
			exited(1, now.Add(time.Minute))}}, now},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod := &corev1.Pod{Status: tc.status}
			if got := terminalTime(pod, now); !got.Equal(tc.want) {
				t.Errorf("terminalTime = %v, want %v", got, tc.want)
			}
		})
	}
}

// An agent restart forgets which finished pods it reported and reports them
// again. Stamped with the time of the restart, a Job pod that failed hours
// earlier would read as a new failure.
func TestNodeLocal_RestartReplaysAFinishedPodAtItsFinishTime(t *testing.T) {
	finished := time.Now().Add(-6 * time.Hour).Truncate(time.Second)
	failed := fixturePod("shop", "report-29348520-abcde", "uid-failed", controller("Job", "report-29348520"), "job")
	failed.Status.Phase = corev1.PodFailed
	failed.Status.ContainerStatuses[0].State = corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, FinishedAt: metav1.Time{Time: finished}},
	}
	running := fixturePods()[0]
	c, sink := newNodeLocalForTest(t, fixtureKubelet(t), []*corev1.Pod{failed, running})

	if err := c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, pods, ctrs := sent(sink)
	at := func(ts int64) time.Time { return time.Unix(0, ts) }
	for _, p := range pods {
		live := at(p.TimestampUnixNano).After(finished.Add(time.Hour))
		if (p.Pod == failed.Name) == live {
			t.Errorf("pod %s stamped %v", p.Pod, at(p.TimestampUnixNano))
		}
	}
	for _, m := range ctrs {
		if m.Pod == failed.Name && !at(m.TimestampUnixNano).Equal(finished) {
			t.Errorf("container of the failed pod stamped %v, want %v", at(m.TimestampUnixNano), finished)
		}
	}
}

// A pod that finished before the server's window is not sent after a restart: the
// server already has it, or would refuse it and make the agent warn about this
// host's clock.
func TestNodeLocal_RestartDoesNotReplayAPodFinishedBeforeTheServerWindow(t *testing.T) {
	failed := fixturePod("shop", "report-29348520-abcde", "uid-old", controller("Job", "report-29348520"), "job")
	failed.Status.Phase = corev1.PodFailed
	failed.Status.ContainerStatuses[0].State = corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: 1, FinishedAt: metav1.Time{Time: time.Now().Add(-23 * 24 * time.Hour)}},
	}
	running := fixturePods()[0]
	c, sink := newNodeLocalForTest(t, fixtureKubelet(t), []*corev1.Pod{failed, running})

	if err := c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, pods, ctrs := sent(sink)
	for _, p := range pods {
		if p.Pod == failed.Name {
			t.Errorf("pod finished 23 days ago sent, stamped %v", time.Unix(0, p.TimestampUnixNano))
		}
	}
	for _, m := range ctrs {
		if m.Pod == failed.Name {
			t.Errorf("container of a pod finished 23 days ago sent, stamped %v", time.Unix(0, m.TimestampUnixNano))
		}
	}
	if len(pods) == 0 {
		t.Error("the running pod was not sent either")
	}
}

func TestTerminalOnce_FinishedJustInsideTheWindowIsSent(t *testing.T) {
	now := time.Now()
	pod := func(uid string, finished time.Time) *corev1.Pod {
		return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: types.UID(uid)}, Status: corev1.PodStatus{
			Phase: corev1.PodSucceeded, ContainerStatuses: []corev1.ContainerStatus{exited(0, finished)}}}
	}
	got := newTerminalOnce().reportable([]*corev1.Pod{
		pod("inside", now.Add(-finishedReplayWindow+time.Minute)),
		pod("outside", now.Add(-finishedReplayWindow-time.Minute)),
	}, now.UnixNano())
	if len(got) != 1 || got[0].pod.UID != "inside" {
		t.Errorf("reported %v, want only the pod inside the window", got)
	}
}

// The API's status trails the kubelet: a pod can be reported Running after its
// containers stopped. The readers take the latest sample's phase, so the end
// must not be stamped before a live sample already sent.
func TestNodeLocal_FinishedPodStampedAfterItsLastLiveSample(t *testing.T) {
	pod := fixturePod("batch", "job-x", "uid-x", controller("Job", "job-x"), "job")
	c, sink := newNodeLocalForTest(t, fixtureKubelet(t), []*corev1.Pod{pod})
	if err := c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, live, _ := sent(sink)
	pod.Status.Phase = corev1.PodFailed
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		ExitCode: 1, FinishedAt: metav1.Time{Time: time.Unix(0, live[0].TimestampUnixNano).Add(-time.Second)},
	}}
	if err := c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	_, pods, ctrs := sent(sink)
	if len(pods) != 2 || pods[1].TimestampUnixNano <= live[0].TimestampUnixNano {
		t.Fatalf("pod samples = %v, want the Failed one after the Running one", pods)
	}
	if ctrs[1].TimestampUnixNano != pods[1].TimestampUnixNano {
		t.Errorf("container stamped %d, pod %d", ctrs[1].TimestampUnixNano, pods[1].TimestampUnixNano)
	}
}

// A pod that leaves the list — scheduled, so its node reports it from then on —
// is not remembered: the cluster agent sees every pod that ever waited.
func TestTerminalOnce_ForgetsPodsNoLongerListed(t *testing.T) {
	to := newTerminalOnce()
	pending := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "p1"}, Status: corev1.PodStatus{Phase: corev1.PodPending}}
	to.reportable([]*corev1.Pod{pending}, 1)
	to.reportable(nil, 2)
	if len(to.lastLive) != 0 {
		t.Errorf("lastLive = %v, want the pod gone with the list", to.lastLive)
	}
}

func TestPodCollector_UnscheduledFinishedPodAtItsFinishTime(t *testing.T) {
	finished := time.Now().Add(-time.Hour).Truncate(time.Second)
	client := newTestClient()
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "evicted", Namespace: "default"},
		Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "app"}}},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, Conditions: []corev1.PodCondition{
			{Type: corev1.PodScheduled, LastTransitionTime: metav1.Time{Time: finished}}}},
	}
	if _, err := client.Clientset.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	sink := &collectortest.Sink{}
	collect(t, client, NewPodCollector(client, sink, uuid.New()))
	_, pods, _ := sent(sink)
	if len(pods) != 1 || !time.Unix(0, pods[0].TimestampUnixNano).Equal(finished) {
		t.Fatalf("pods = %v, want one stamped %v", pods, finished)
	}
}

// The kubelet's last delete, once the containers have stopped, has a grace of
// 0, and the API server rewrites deletionTimestamp to that moment
// (BeforeDelete). The object of the DELETE event therefore says the deletion was
// requested after the container died; only the request seen when it was made
// tells the truth.
func TestPodPhase_TheFinalDeleteRewritesTheTimestamp(t *testing.T) {
	requested := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	killed := requested.Add(30 * time.Second)
	zero := int64(0)
	final := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			DeletionTimestamp:          &metav1.Time{Time: killed.Add(time.Second)},
			DeletionGracePeriodSeconds: &zero,
		},
		Status: corev1.PodStatus{Phase: corev1.PodFailed, ContainerStatuses: []corev1.ContainerStatus{exited(137, killed)}},
	}

	if got := podPhase(final, deletionRequested(final)); got != "Failed" {
		t.Errorf("from the final object alone = %q; the trap this test documents is gone, revisit", got)
	}
	if got := podPhase(final, requested); got != "Terminated" {
		t.Errorf("with the request seen when it was made = %q, want Terminated", got)
	}
}
