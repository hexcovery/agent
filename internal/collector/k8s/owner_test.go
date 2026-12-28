package k8s

import (
	"testing"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func ownedPod(name string, owners ...metav1.OwnerReference) *corev1.Pod {
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, OwnerReferences: owners}}
}

func controller(kind, name string) metav1.OwnerReference {
	yes := true
	return metav1.OwnerReference{Kind: kind, Name: name, Controller: &yes}
}

func TestControllerOf(t *testing.T) {
	if got := controllerOf([]metav1.OwnerReference{{Kind: "Foo", Name: "a"}}); got != nil {
		t.Errorf("no owner is the controller, got %v", got)
	}
	got := controllerOf([]metav1.OwnerReference{{Kind: "Foo", Name: "first"}, controller("Bar", "second")})
	if got == nil || got.Name != "second" {
		t.Errorf("got %v, want the owner marked as the controller", got)
	}
}

// The cluster agent reads the parent from the ReplicaSet or Job itself, so a
// name that only looks like a Deployment's stays what it is.
func TestWorkloadOf(t *testing.T) {
	owned := func(name string, owners ...metav1.OwnerReference) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: "shop", OwnerReferences: owners}
	}
	in := NewInformers(fake.NewSimpleClientset(
		&appsv1.ReplicaSet{ObjectMeta: owned("web-rs", controller("Deployment", "web"))},
		&appsv1.ReplicaSet{ObjectMeta: owned("bare-6d54548c55")},
		&batchv1.Job{ObjectMeta: owned("nightly-1", controller("CronJob", "nightly"))},
		&batchv1.Job{ObjectMeta: owned("migrate-29348520")},
	), "")
	in.Start(t.Context())

	for _, tt := range []struct {
		owner              []metav1.OwnerReference
		wantKind, wantName string
	}{
		{[]metav1.OwnerReference{controller("ReplicaSet", "web-rs")}, "Deployment", "web"},
		{[]metav1.OwnerReference{controller("ReplicaSet", "bare-6d54548c55")}, "ReplicaSet", "bare-6d54548c55"},
		{[]metav1.OwnerReference{controller("ReplicaSet", "gone")}, "ReplicaSet", "gone"},
		{[]metav1.OwnerReference{controller("Job", "nightly-1")}, "CronJob", "nightly"},
		{[]metav1.OwnerReference{controller("Job", "migrate-29348520")}, "Job", "migrate-29348520"},
		{[]metav1.OwnerReference{controller("StatefulSet", "db")}, "StatefulSet", "db"},
		{nil, "Pod", "p"},
	} {
		kind, name := in.workloadOf(&corev1.Pod{ObjectMeta: owned("p", tt.owner...)})
		if kind != tt.wantKind || name != tt.wantName {
			t.Errorf("owner %v: got %s/%s, want %s/%s", tt.owner, kind, name, tt.wantKind, tt.wantName)
		}
	}
}

func TestWorkloadFromOwner(t *testing.T) {
	tests := []struct {
		name     string
		pod      *corev1.Pod
		wantKind string
		wantName string
	}{
		{"deployment via replicaset hash", ownedPod("api-6d54548c55-64jwd", controller("ReplicaSet", "api-6d54548c55")), "Deployment", "api"},
		{"deployment name with dashes", ownedPod("x", controller("ReplicaSet", "shop-order-worker-696bd64c88")),
			"Deployment", "shop-order-worker"},
		{"replicaset with a digits suffix (pre-1.8 naming)", ownedPod("x", controller("ReplicaSet", "web-1234567890")),
			"Deployment", "web"},
		{"bare replicaset: suffix outside the hash alphabet", ownedPod("x", controller("ReplicaSet", "frontend-abc")),
			"ReplicaSet", "frontend-abc"},
		{"bare replicaset: suffix too short", ownedPod("x", controller("ReplicaSet", "frontend-z9")), "ReplicaSet", "frontend-z9"},
		{"bare replicaset: no dash", ownedPod("x", controller("ReplicaSet", "frontend")), "ReplicaSet", "frontend"},
		{"cronjob via job schedule suffix", ownedPod("x", controller("Job", "db-nightly-29348520")), "CronJob", "db-nightly"},
		{"bare job: non-numeric suffix", ownedPod("x", controller("Job", "migrate-abcde")), "Job", "migrate-abcde"},
		{"bare job: short numeric suffix", ownedPod("x", controller("Job", "migrate-12")), "Job", "migrate-12"},
		{"statefulset as is", ownedPod("db-0", controller("StatefulSet", "db")), "StatefulSet", "db"},
		{"daemonset as is", ownedPod("agent-d2qpg", controller("DaemonSet", "agent")), "DaemonSet", "agent"},
		{"no owner: the pod itself", ownedPod("debug"), "Pod", "debug"},
		{"non-controller owner falls back to the first reference",
			ownedPod("x", metav1.OwnerReference{Kind: "ReplicaSet", Name: "api-6d54548c55"}), "Deployment", "api"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			kind, name := workloadFromOwner(tt.pod)
			if kind != tt.wantKind || name != tt.wantName {
				t.Errorf("workloadFromOwner = (%q, %q), want (%q, %q)", kind, name, tt.wantKind, tt.wantName)
			}
		})
	}
}
