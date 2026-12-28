package k8s

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
	metricsfake "k8s.io/metrics/pkg/client/clientset/versioned/fake"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/collector/collectortest"
)

func newTestClient() *Client {
	return &Client{
		Clientset:     fake.NewSimpleClientset(),
		MetricsClient: metricsfake.NewSimpleClientset(),
		ClusterName:   "test-cluster",
	}
}

// collect runs one collection over what the client's API holds now.
func collect(t *testing.T, client *Client, c collector.Collector) {
	t.Helper()
	client.Informers = NewInformers(client.Clientset, "")
	client.Informers.Start(t.Context())
	if err := c.Collect(t.Context()); err != nil {
		t.Fatalf("%s: %v", c.Name(), err)
	}
}

func TestPodCollector_OnPodDelete_EmitsTerminal(t *testing.T) {
	client := newTestClient()
	sink := &collectortest.Sink{}
	pc := NewPodCollector(client, sink, uuid.New())

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web-1", Namespace: "shop"},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
	pc.OnPodDelete(pod)

	if len(sink.Messages()) != 1 {
		t.Fatalf("expected 1 message, got %d", len(sink.Messages()))
	}
	pods := sink.Messages()[0].K8sPods
	if len(pods) != 1 {
		t.Fatalf("expected 1 pod metric, got %d", len(pods))
	}
	m := pods[0]
	if !m.Terminal {
		t.Errorf("terminal sample must set Terminal=true")
	}
	if m.Pod != "web-1" || m.Namespace != "shop" {
		t.Errorf("terminal sample lost identity: pod=%q ns=%q", m.Pod, m.Namespace)
	}
	if m.Phase != "Pending" {
		t.Errorf("terminal sample should carry the last-known phase, got %q", m.Phase)
	}
}

func TestPodCollector_OnPodDelete_Tombstone(t *testing.T) {
	client := newTestClient()
	sink := &collectortest.Sink{}
	pc := NewPodCollector(client, sink, uuid.New())

	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "w", Namespace: "n"}}
	pc.OnPodDelete(cache.DeletedFinalStateUnknown{Key: "n/w", Obj: pod})

	if len(sink.Messages()) != 1 || len(sink.Messages()[0].K8sPods) != 1 || !sink.Messages()[0].K8sPods[0].Terminal {
		t.Fatalf("a tombstone delete should still emit one terminal sample")
	}
}

// A finished Job pod lingers in the API; the collector must emit its terminal
// state once (so last_seen freezes at completion) and then stop re-reporting it,
// while a running pod is emitted every scrape.
func TestPodCollector_TerminalPodEmittedOncePerLifecycle(t *testing.T) {
	client := newTestClient()
	sink := &collectortest.Sink{}
	pc := NewPodCollector(client, sink, uuid.New())

	// A pod can fail before any node takes it (e.g. evicted by quota).
	done := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "job-done", Namespace: "default", UID: "uid-done"},
		Status:     corev1.PodStatus{Phase: corev1.PodFailed},
	}
	running := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "default", UID: "uid-web"},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
	for _, p := range []*corev1.Pod{done, running} {
		if _, err := client.Clientset.CoreV1().Pods("default").Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
			t.Fatalf("create pod: %v", err)
		}
	}

	countPod := func(name string) int {
		n := 0
		for _, msg := range sink.Messages() {
			for _, m := range msg.K8sPods {
				if m.Pod == name {
					n++
				}
			}
		}
		return n
	}

	for i := 0; i < 2; i++ {
		collect(t, client, pc)
	}

	if got := countPod("job-done"); got != 1 {
		t.Errorf("terminal pod emitted %d times, want 1 (should not keep bumping last_seen)", got)
	}
	if got := countPod("web"); got != 2 {
		t.Errorf("pending pod emitted %d times, want 2", got)
	}

	// Delete prunes the marker (bounded memory) and emits the terminal sample.
	pc.OnPodDelete(done)
	pc.terminal.mu.Lock()
	_, still := pc.terminal.seen[done.UID]
	pc.terminal.mu.Unlock()
	if still {
		t.Error("OnPodDelete should prune the terminal marker for the deleted pod")
	}
}

func TestNamespaceCollector(t *testing.T) {
	client := newTestClient()
	sink := &collectortest.Sink{}
	clusterCollector := NewNamespaceCollector(client, sink, uuid.New())

	// Create test namespace
	ns := &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-ns",
		},
		Status: corev1.NamespaceStatus{
			Phase: corev1.NamespaceActive,
		},
	}

	_, err := client.Clientset.CoreV1().Namespaces().Create(context.Background(), ns, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create namespace: %v", err)
	}

	// Create test pods in namespace
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "test-ns",
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
		},
	}

	_, err = client.Clientset.CoreV1().Pods("test-ns").Create(context.Background(), pod, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create pod: %v", err)
	}

	// Collect
	collect(t, client, clusterCollector)

	// Verify
	if len(sink.Messages()) != 1 {
		t.Fatalf("Expected 1 message, got %d", len(sink.Messages()))
	}
	if len(sink.Messages()[0].K8sNamespaces) != 1 {
		t.Fatalf("Expected 1 namespace metric, got %d", len(sink.Messages()[0].K8sNamespaces))
	}

	metric := sink.Messages()[0].K8sNamespaces[0]
	if metric.Namespace != "test-ns" {
		t.Errorf("Namespace = %s, want test-ns", metric.Namespace)
	}
	if metric.PodsRunning != 1 {
		t.Errorf("PodsRunning = %d, want 1", metric.PodsRunning)
	}
}

func TestPodCollector(t *testing.T) {
	client := newTestClient()
	sink := &collectortest.Sink{}
	clusterCollector := NewPodCollector(client, sink, uuid.New())

	// Create test pod
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "nginx",
					Image: "nginx:latest",
					Resources: corev1.ResourceRequirements{
						Requests: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("100m"),
							corev1.ResourceMemory: resource.MustParse("128Mi"),
						},
						Limits: corev1.ResourceList{
							corev1.ResourceCPU:    resource.MustParse("200m"),
							corev1.ResourceMemory: resource.MustParse("256Mi"),
						},
					},
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:         "nginx",
					Ready:        true,
					RestartCount: 0,
					State: corev1.ContainerState{
						Running: &corev1.ContainerStateRunning{},
					},
				},
			},
		},
	}

	_, err := client.Clientset.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create pod: %v", err)
	}

	// Collect
	collect(t, client, clusterCollector)

	// Verify
	if len(sink.Messages()) != 1 {
		t.Fatalf("Expected 1 message, got %d", len(sink.Messages()))
	}
	if len(sink.Messages()[0].K8sPods) != 1 {
		t.Fatalf("Expected 1 pod metric, got %d", len(sink.Messages()[0].K8sPods))
	}

	metric := sink.Messages()[0].K8sPods[0]
	if metric.Pod != "test-pod" {
		t.Errorf("Pod = %s, want test-pod", metric.Pod)
	}
	if metric.Phase != "Running" {
		t.Errorf("Phase = %s, want Running", metric.Phase)
	}
	if metric.ContainersReady != 1 {
		t.Errorf("ContainersReady = %d, want 1", metric.ContainersReady)
	}
}

func TestContainerCollector(t *testing.T) {
	client := newTestClient()
	sink := &collectortest.Sink{}
	clusterCollector := NewContainerCollector(client, sink, uuid.New())

	// Create test pod with container
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pod",
			Namespace: "default",
		},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "nginx",
					Image: "nginx:latest",
				},
			},
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			ContainerStatuses: []corev1.ContainerStatus{
				{
					Name:        "nginx",
					ContainerID: "containerd://abc123",
					Ready:       true,
					State: corev1.ContainerState{
						Running: &corev1.ContainerStateRunning{},
					},
				},
			},
		},
	}

	_, err := client.Clientset.CoreV1().Pods("default").Create(context.Background(), pod, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create pod: %v", err)
	}

	// Collect
	collect(t, client, clusterCollector)

	// Verify
	if len(sink.Messages()) != 1 {
		t.Fatalf("Expected 1 message, got %d", len(sink.Messages()))
	}
	if len(sink.Messages()[0].K8sContainers) != 1 {
		t.Fatalf("Expected 1 container metric, got %d", len(sink.Messages()[0].K8sContainers))
	}

	metric := sink.Messages()[0].K8sContainers[0]
	if metric.Container != "nginx" {
		t.Errorf("Container = %s, want nginx", metric.Container)
	}
	if metric.State != "Running" {
		t.Errorf("State = %s, want Running", metric.State)
	}
}

func TestWorkloadCollector(t *testing.T) {
	client := newTestClient()
	sink := &collectortest.Sink{}
	clusterCollector := NewWorkloadCollector(client, sink, uuid.New())

	// Create test deployment
	replicas := int32(3)
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-deployment",
			Namespace: "default",
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{"app": "test"},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{"app": "test"},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "nginx", Image: "nginx"},
					},
				},
			},
		},
		Status: appsv1.DeploymentStatus{
			Replicas:          3,
			ReadyReplicas:     2,
			AvailableReplicas: 2,
			UpdatedReplicas:   3,
		},
	}

	_, err := client.Clientset.AppsV1().Deployments("default").Create(context.Background(), deployment, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create deployment: %v", err)
	}

	// Collect
	collect(t, client, clusterCollector)

	// Verify
	if len(sink.Messages()) != 1 {
		t.Fatalf("Expected 1 message, got %d", len(sink.Messages()))
	}
	if len(sink.Messages()[0].K8sWorkloads) != 1 {
		t.Fatalf("Expected 1 workload metric, got %d", len(sink.Messages()[0].K8sWorkloads))
	}

	metric := sink.Messages()[0].K8sWorkloads[0]
	if metric.WorkloadName != "test-deployment" {
		t.Errorf("WorkloadName = %s, want test-deployment", metric.WorkloadName)
	}
	if metric.WorkloadKind != "Deployment" {
		t.Errorf("WorkloadKind = %s, want Deployment", metric.WorkloadKind)
	}
	if metric.ReplicasDesired != 3 {
		t.Errorf("ReplicasDesired = %d, want 3", metric.ReplicasDesired)
	}
}

// Kubernetes counts the unavailable replicas of a Deployment and a DaemonSet,
// and gives conditions to a Deployment only: elsewhere the two are unknown.
func TestWorkloadCollector_WhatTheKindDoesNotReport(t *testing.T) {
	ctx := context.Background()
	client := newTestClient()
	sink := &collectortest.Sink{}
	meta := metav1.ObjectMeta{Name: "w", Namespace: "default"}
	apps := client.Clientset.AppsV1()
	deploy := &appsv1.Deployment{ObjectMeta: meta, Status: appsv1.DeploymentStatus{
		UnavailableReplicas: 1,
		Conditions: []appsv1.DeploymentCondition{
			{Type: appsv1.DeploymentAvailable, Status: corev1.ConditionFalse},
			{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionTrue},
		},
	}}
	if _, err := apps.Deployments("default").Create(ctx, deploy, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := apps.StatefulSets("default").Create(ctx, &appsv1.StatefulSet{ObjectMeta: meta}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	ds := &appsv1.DaemonSet{ObjectMeta: meta, Status: appsv1.DaemonSetStatus{DesiredNumberScheduled: 3, NumberAvailable: 3}}
	if _, err := apps.DaemonSets("default").Create(ctx, ds, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	collect(t, client, NewWorkloadCollector(client, sink, uuid.New()))

	flag := func(b *bool) string {
		if b == nil {
			return "absent"
		}
		return strconv.FormatBool(*b)
	}
	want := map[string]string{
		"Deployment":  "unavailable 1, available false, progressing true",
		"StatefulSet": "unavailable -1, available absent, progressing absent",
		"DaemonSet":   "unavailable 0, available absent, progressing absent",
	}
	workloads := sink.Messages()[0].K8sWorkloads
	if len(workloads) != len(want) {
		t.Fatalf("workloads = %d, want %d", len(workloads), len(want))
	}
	for _, w := range workloads {
		got := fmt.Sprintf("unavailable %v, available %s, progressing %s",
			num(w.ReplicasUnavailable), flag(w.ConditionsAvailable), flag(w.ConditionsProgressing))
		if got != want[w.WorkloadKind] {
			t.Errorf("%s: %s, want %s", w.WorkloadKind, got, want[w.WorkloadKind])
		}
	}
}

// Desired is what the spec asks for, also while fewer pods exist: a quota or an
// admission webhook refusing them must not read as nothing missing.
func TestWorkloadCollector_DesiredReplicasFromSpec(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		spec *int32
		want uint32
	}{
		{"set", new(int32(5)), 5},
		{"scaled to zero", new(int32(0)), 0},
		{"not set, the Kubernetes default", nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newTestClient()
			sink := &collectortest.Sink{}
			meta := metav1.ObjectMeta{Name: "w", Namespace: "default"}
			apps := client.Clientset.AppsV1()
			deploy := &appsv1.Deployment{ObjectMeta: meta,
				Spec: appsv1.DeploymentSpec{Replicas: tc.spec}, Status: appsv1.DeploymentStatus{Replicas: 2}}
			if _, err := apps.Deployments("default").Create(ctx, deploy, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			sts := &appsv1.StatefulSet{ObjectMeta: meta,
				Spec: appsv1.StatefulSetSpec{Replicas: tc.spec}, Status: appsv1.StatefulSetStatus{Replicas: 2}}
			if _, err := apps.StatefulSets("default").Create(ctx, sts, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			collect(t, client, NewWorkloadCollector(client, sink, uuid.New()))
			workloads := sink.Messages()[0].K8sWorkloads
			if len(workloads) != 2 {
				t.Fatalf("workloads = %d, want 2", len(workloads))
			}
			for _, w := range workloads {
				if w.ReplicasDesired != tc.want {
					t.Errorf("%s: desired %d, want %d", w.WorkloadKind, w.ReplicasDesired, tc.want)
				}
			}
		})
	}
}

func TestJobCollector(t *testing.T) {
	client := newTestClient()
	sink := &collectortest.Sink{}
	clusterCollector := NewJobCollector(client, sink, uuid.New())

	// Create test job
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-job",
			Namespace: "default",
		},
		Spec: batchv1.JobSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "worker", Image: "busybox"},
					},
					RestartPolicy: corev1.RestartPolicyNever,
				},
			},
		},
		Status: batchv1.JobStatus{
			Active:    1,
			Succeeded: 0,
			Failed:    0,
		},
	}

	_, err := client.Clientset.BatchV1().Jobs("default").Create(context.Background(), job, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create job: %v", err)
	}

	// Collect
	collect(t, client, clusterCollector)

	// Verify
	if len(sink.Messages()) != 1 {
		t.Fatalf("Expected 1 message, got %d", len(sink.Messages()))
	}
	if len(sink.Messages()[0].K8sJobs) != 1 {
		t.Fatalf("Expected 1 job metric, got %d", len(sink.Messages()[0].K8sJobs))
	}

	metric := sink.Messages()[0].K8sJobs[0]
	if metric.Job != "test-job" {
		t.Errorf("Job = %s, want test-job", metric.Job)
	}
	if metric.PodsActive != 1 {
		t.Errorf("PodsActive = %d, want 1", metric.PodsActive)
	}
	// Not started, and its spec sets neither count.
	if metric.DurationSeconds != nil || metric.Parallelism != nil || metric.Completions != nil {
		t.Errorf("duration %v, parallelism %v, completions %v, want all absent", metric.DurationSeconds, metric.Parallelism, metric.Completions)
	}
}

func TestJobCollector_StartedWithCounts(t *testing.T) {
	ctx := context.Background()
	client := newTestClient()
	sink := &collectortest.Sink{}
	start := metav1.NewTime(time.Now().Add(-time.Hour))
	end := metav1.NewTime(start.Add(90 * time.Second))
	job := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"},
		Spec:       batchv1.JobSpec{Parallelism: new(int32(0)), Completions: new(int32(5))},
		Status:     batchv1.JobStatus{StartTime: &start, CompletionTime: &end},
	}
	if _, err := client.Clientset.BatchV1().Jobs("default").Create(ctx, job, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	collect(t, client, NewJobCollector(client, sink, uuid.New()))
	m := sink.Messages()[0].K8sJobs[0]
	expectAll(t, "job", []expectation{
		{"duration_seconds", num(m.DurationSeconds), 90},
		{"parallelism", num(m.Parallelism), 0},
		{"completions", num(m.Completions), 5},
	})
}

// Kubernetes gives a completion time to a Job that completed only: a failed one
// lasted until its Failed condition, not until now.
func TestJobCollector_DurationOfAFailedJob(t *testing.T) {
	start := metav1.NewTime(time.Now().Add(-time.Hour))
	failed := metav1.NewTime(start.Add(90 * time.Second))
	for _, tc := range []struct {
		name string
		cond batchv1.JobConditionType
		want float64
	}{
		{"failed", batchv1.JobFailed, 90},
		{"its pods still stopping", batchv1.JobFailureTarget, 3600},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			client := newTestClient()
			sink := &collectortest.Sink{}
			job := &batchv1.Job{
				ObjectMeta: metav1.ObjectMeta{Name: "j", Namespace: "default"},
				Status: batchv1.JobStatus{StartTime: &start, Conditions: []batchv1.JobCondition{
					{Type: tc.cond, Status: corev1.ConditionTrue, LastTransitionTime: failed},
				}},
			}
			if _, err := client.Clientset.BatchV1().Jobs("default").Create(ctx, job, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			collect(t, client, NewJobCollector(client, sink, uuid.New()))
			m := sink.Messages()[0].K8sJobs[0]
			if m.DurationSeconds == nil || math.Abs(float64(*m.DurationSeconds)-tc.want) > 5 {
				t.Errorf("duration %v, want about %v", num(m.DurationSeconds), tc.want)
			}
			if m.CompletionTimeUnixNano != 0 {
				t.Errorf("completion time %d, want none", m.CompletionTimeUnixNano)
			}
		})
	}
}

func TestHPACollector(t *testing.T) {
	client := newTestClient()
	sink := &collectortest.Sink{}
	clusterCollector := NewHPACollector(client, sink, uuid.New())

	// Create test HPA
	minReplicas := int32(2)
	targetCPU := int32(80)
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-hpa",
			Namespace: "default",
		},
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{
			ScaleTargetRef: autoscalingv2.CrossVersionObjectReference{
				Kind: "Deployment",
				Name: "test-deployment",
			},
			MinReplicas: &minReplicas,
			MaxReplicas: 10,
			Metrics: []autoscalingv2.MetricSpec{
				{
					Type: autoscalingv2.ResourceMetricSourceType,
					Resource: &autoscalingv2.ResourceMetricSource{
						Name: corev1.ResourceCPU,
						Target: autoscalingv2.MetricTarget{
							Type:               autoscalingv2.UtilizationMetricType,
							AverageUtilization: &targetCPU,
						},
					},
				},
			},
		},
		Status: autoscalingv2.HorizontalPodAutoscalerStatus{
			CurrentReplicas: 3,
			DesiredReplicas: 3,
		},
	}

	_, err := client.Clientset.AutoscalingV2().HorizontalPodAutoscalers("default").Create(context.Background(), hpa, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create HPA: %v", err)
	}

	// Collect
	collect(t, client, clusterCollector)

	// Verify
	if len(sink.Messages()) != 1 {
		t.Fatalf("Expected 1 message, got %d", len(sink.Messages()))
	}
	if len(sink.Messages()[0].K8sHPAs) != 1 {
		t.Fatalf("Expected 1 HPA metric, got %d", len(sink.Messages()[0].K8sHPAs))
	}

	metric := sink.Messages()[0].K8sHPAs[0]
	if metric.Hpa != "test-hpa" {
		t.Errorf("Hpa = %s, want test-hpa", metric.Hpa)
	}
	if metric.ReplicasMin != 2 {
		t.Errorf("ReplicasMin = %d, want 2", metric.ReplicasMin)
	}
}

func TestPVCCollector(t *testing.T) {
	client := newTestClient()
	sink := &collectortest.Sink{}
	clusterCollector := NewPVCCollector(client, sink, uuid.New())

	// Create test PVC
	storageClass := "standard"
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-pvc",
			Namespace: "default",
		},
		Spec: corev1.PersistentVolumeClaimSpec{
			StorageClassName: &storageClass,
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceStorage: resource.MustParse("10Gi"),
				},
			},
		},
		Status: corev1.PersistentVolumeClaimStatus{
			Phase: corev1.ClaimBound,
			Capacity: corev1.ResourceList{
				corev1.ResourceStorage: resource.MustParse("10Gi"),
			},
		},
	}

	_, err := client.Clientset.CoreV1().PersistentVolumeClaims("default").Create(context.Background(), pvc, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create PVC: %v", err)
	}

	// Collect
	collect(t, client, clusterCollector)

	// Verify
	if len(sink.Messages()) != 1 {
		t.Fatalf("Expected 1 message, got %d", len(sink.Messages()))
	}
	if len(sink.Messages()[0].K8sPVCs) != 1 {
		t.Fatalf("Expected 1 PVC metric, got %d", len(sink.Messages()[0].K8sPVCs))
	}

	metric := sink.Messages()[0].K8sPVCs[0]
	if metric.Pvc != "test-pvc" {
		t.Errorf("Pvc = %s, want test-pvc", metric.Pvc)
	}
	if metric.StorageClass != "standard" {
		t.Errorf("StorageClass = %s, want standard", metric.StorageClass)
	}
	if metric.Phase != "Bound" || metric.GetCapacityBytes() != 10<<30 {
		t.Errorf("phase/capacity = %s/%d, want Bound/%d", metric.Phase, metric.GetCapacityBytes(), 10<<30)
	}
}

// A claim waiting for its volume has no size, whatever it asks for.
func TestPVCCollector_UnboundClaimHasNoCapacity(t *testing.T) {
	client := newTestClient()
	sink := &collectortest.Sink{}
	pvc := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: "waiting", Namespace: "default"},
		Spec: corev1.PersistentVolumeClaimSpec{Resources: corev1.VolumeResourceRequirements{
			Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse("10Gi")},
		}},
		Status: corev1.PersistentVolumeClaimStatus{Phase: corev1.ClaimPending},
	}
	_, err := client.Clientset.CoreV1().PersistentVolumeClaims("default").Create(context.Background(), pvc, metav1.CreateOptions{})
	if err != nil {
		t.Fatalf("Create PVC: %v", err)
	}
	collect(t, client, NewPVCCollector(client, sink, uuid.New()))
	metric := sink.Messages()[0].K8sPVCs[0]
	if metric.Phase != "Pending" || metric.CapacityBytes != nil {
		t.Errorf("phase/capacity = %s/%v, want Pending and no capacity", metric.Phase, metric.CapacityBytes)
	}
}

func TestAutoDetectClusterName(t *testing.T) {
	for _, name := range []string{"CLUSTER_NAME", "K8S_CLUSTER_NAME", "EKS_CLUSTER_NAME", "GKE_CLUSTER_NAME", "AKS_CLUSTER_NAME"} {
		t.Setenv(name, "")
	}
	tests := []struct {
		name      string
		inCluster bool
		want      string
	}{
		{"in-cluster", true, "unknown-cluster"},
		{"local", false, "local-cluster"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := autoDetectClusterName(tt.inCluster)
			if got != tt.want {
				t.Errorf("autoDetectClusterName() = %s, want %s", got, tt.want)
			}
		})
	}
}
