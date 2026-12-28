package k8s

import (
	"reflect"
	"testing"

	ingestpb "github.com/hexcovery/api/ingest/v1"
	corev1 "k8s.io/api/core/v1"
)

func TestContainerStatus(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{
		{Name: "app", RestartCount: 4},
		{Name: "sidecar", RestartCount: 1},
	}}}
	if got := containerStatus(pod, "sidecar"); got == nil || got.RestartCount != 1 {
		t.Errorf("containerStatus(sidecar) = %+v, want the sidecar status", got)
	}
	if got := containerStatus(pod, "missing"); got != nil {
		t.Errorf("containerStatus(missing) = %+v, want nil", got)
	}
}

// A sidecar is an init container that keeps running: it counts and is reported
// like the others, an init container that ends is not.
func TestSidecarsAreReported(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	up := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	pod := fixturePod("shop", "web", "uid-web", controller("StatefulSet", "web"), "app")
	pod.Spec.InitContainers = []corev1.Container{{Name: "setup"}, {Name: "proxy", Image: "img/proxy", RestartPolicy: &always}}
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{
		{Name: "setup", Ready: true},
		{Name: "proxy", Ready: true, RestartCount: 1, State: up},
	}
	c, sink := newNodeLocalForTest(t, fixtureKubelet(t), []*corev1.Pod{pod})
	if err := c.Collect(t.Context()); err != nil {
		t.Fatal(err)
	}
	_, pods, ctrs := sent(sink)
	if pods[0].ContainersTotal != 2 || pods[0].ContainersReady != 2 {
		t.Errorf("containers ready/total = %d/%d, want 2/2", pods[0].ContainersReady, pods[0].ContainersTotal)
	}
	if len(ctrs) != 2 || ctrs[1].Container != "proxy" || ctrs[1].State != "Running" || ctrs[1].Restarts != 1 {
		t.Errorf("containers = %v, want app and proxy, running", ctrs)
	}
	stats := namespacePodStats([]*corev1.Pod{pod})["shop"]
	if stats.containers != 2 || stats.containersRunning != 2 {
		t.Errorf("namespace containers running/total = %d/%d, want 2/2", stats.containersRunning, stats.containers)
	}
}

func TestApplyContainerStatus(t *testing.T) {
	cases := []struct {
		name       string
		status     corev1.ContainerStatus
		wantState  string
		wantReady  bool
		wantReason string
		wantExit   *int32
	}{
		{
			name:      "running and ready",
			status:    corev1.ContainerStatus{Ready: true, RestartCount: 3, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}},
			wantState: "Running", wantReady: true,
		},
		{
			name:      "waiting",
			status:    corev1.ContainerStatus{State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}},
			wantState: "Waiting",
		},
		{
			name: "terminated after an OOM kill",
			status: corev1.ContainerStatus{
				State:                corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 137}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}},
			},
			wantState: "Terminated", wantReason: "OOMKilled", wantExit: new(int32(137)),
		},
		{
			name: "an earlier run ended well",
			status: corev1.ContainerStatus{
				State:                corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
				LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Completed"}},
			},
			wantState: "Running", wantReason: "Completed", wantExit: new(int32),
		},
		{name: "no state yet", status: corev1.ContainerStatus{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			metric := &ingestpb.K8SContainerMetric{}
			applyContainerStatus(metric, &c.status)
			wantRestarts := uint32(c.status.RestartCount)
			if metric.State != c.wantState || metric.Ready != c.wantReady || metric.Restarts != wantRestarts {
				t.Errorf("state/ready/restarts = %q/%t/%d, want %q/%t/%d",
					metric.State, metric.Ready, metric.Restarts, c.wantState, c.wantReady, wantRestarts)
			}
			if metric.LastTerminatedReason != c.wantReason || !reflect.DeepEqual(metric.LastTerminatedExitCode, c.wantExit) {
				t.Errorf("last termination = %q/%d (reported %t), want %q/%v",
					metric.LastTerminatedReason, metric.GetLastTerminatedExitCode(), metric.LastTerminatedExitCode != nil, c.wantReason, c.wantExit)
			}
		})
	}
}
