package k8s

import (
	"context"
	"strconv"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestParseLogPath_VarLogPods(t *testing.T) {
	tests := []struct {
		path     string
		wantNs   string
		wantPod  string
		wantCont string
	}{
		{
			path:     "/var/log/pods/ecommerce_payment-service-7b4c6_abc12345/payment-container/0.log",
			wantNs:   "ecommerce",
			wantPod:  "payment-service-7b4c6",
			wantCont: "payment-container",
		},
		{
			path:     "/var/log/pods/default_nginx-xyz_uid123/nginx/1.log",
			wantNs:   "default",
			wantPod:  "nginx-xyz",
			wantCont: "nginx",
		},
	}

	for _, tt := range tests {
		t.Run(tt.path, func(t *testing.T) {
			ns, pod, cont := parseLogPath(tt.path)
			if ns != tt.wantNs {
				t.Errorf("namespace = %q, want %q", ns, tt.wantNs)
			}
			if pod != tt.wantPod {
				t.Errorf("pod = %q, want %q", pod, tt.wantPod)
			}
			if cont != tt.wantCont {
				t.Errorf("container = %q, want %q", cont, tt.wantCont)
			}
		})
	}
}

func TestParseLogPath_VarLogContainers(t *testing.T) {
	ns, pod, cont := parseLogPath("/var/log/containers/payment-service-7b4c6_ecommerce_payment-container-abc123def.log")
	if ns != "ecommerce" {
		t.Errorf("namespace = %q, want ecommerce", ns)
	}
	if pod != "payment-service-7b4c6" {
		t.Errorf("pod = %q, want payment-service-7b4c6", pod)
	}
	if cont != "payment-container" {
		t.Errorf("container = %q, want payment-container", cont)
	}
}

func TestParseLogPath_InvalidPath(t *testing.T) {
	ns, pod, cont := parseLogPath("/var/log/syslog")
	if ns != "" || pod != "" || cont != "" {
		t.Errorf("expected empty for non-K8s path, got ns=%q pod=%q cont=%q", ns, pod, cont)
	}
}

func TestEnrichFromPath_NoData(t *testing.T) {
	e := &LogEnricher{
		pods: make(map[string]*podInfo),
	}

	meta := e.EnrichFromPath("/var/log/pods/default_nginx-abc_uid/nginx/0.log")
	if meta == nil {
		t.Fatal("expected non-nil metadata")
	}
	if meta.Namespace != "default" {
		t.Errorf("namespace = %q, want default", meta.Namespace)
	}
	if meta.Pod != "nginx-abc" {
		t.Errorf("pod = %q, want nginx-abc", meta.Pod)
	}
	if meta.Service != "" {
		t.Errorf("service should be empty without pod data, got %q", meta.Service)
	}
}

// TestEvictByAge_FullCacheRecentEntries verifies the fallback eviction by
// lastSeen kicks in when the cache is full and no entry is older than the
// staleness cutoff. Without this fallback the cache could grow unbounded if
// Delete events were never received.
func TestEvictByAge_FullCacheRecentEntries(t *testing.T) {
	e := &LogEnricher{pods: make(map[string]*podInfo)}

	// Fill beyond cap with all-recent entries (no entry older than 30 min cutoff).
	now := time.Now()
	overfill := maxPodCacheSize + 50
	for i := 0; i < overfill; i++ {
		key := "default/p-" + strconv.Itoa(i)
		e.pods[key] = &podInfo{
			namespace: "default",
			name:      "p-" + strconv.Itoa(i),
			lastSeen:  now.Add(-time.Duration(overfill-i) * time.Second), // newer i = newer entries
		}
	}

	e.evictLocked()

	if len(e.pods) > maxPodCacheSize {
		t.Errorf("cache size = %d, want <= %d (eviction by age must kick in)",
			len(e.pods), maxPodCacheSize)
	}

	// The newest entry should still be present (last index = newest lastSeen).
	if _, ok := e.pods["default/p-"+strconv.Itoa(overfill-1)]; !ok {
		t.Error("evicted the newest entry; oldest should be evicted first")
	}
}

// TestLogEnricher_InformerPopulatesCache proves the informer path: Start() syncs
// the node-scoped pod informer, so a pod's annotations reach the cache and
// EnrichFromPath resolves its service/project — no hand-rolled watch loop.
func TestLogEnricher_InformerPopulatesCache(t *testing.T) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "payment-svc-abc",
			Namespace: "ecommerce",
			Annotations: map[string]string{
				AnnotationService:          "payment-service",
				AnnotationServiceNamespace: "ecommerce-app",
			},
		},
		Spec: corev1.PodSpec{NodeName: "node-a"},
	}
	e := NewLogEnricher(fake.NewSimpleClientset(pod), "node-a", "test-cluster", nil)
	defer e.Stop()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	meta := e.EnrichFromPath("/var/log/pods/ecommerce_payment-svc-abc_uid/payment/0.log")
	if meta == nil {
		t.Fatal("expected metadata from the informer-synced cache")
	}
	if meta.Service != "payment-service" || meta.ServiceNamespace != "ecommerce-app" {
		t.Errorf("informer did not populate the cache: service=%q ns=%q", meta.Service, meta.ServiceNamespace)
	}
}

// The enricher's node-scoped informer is also the node agent's pod source: it
// lists this node's pods and hands their deletes to the registered hooks.
func TestLogEnricher_ServesThisNodesPodsAndDeletes(t *testing.T) {
	mine := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"}, Spec: corev1.PodSpec{NodeName: "node-a"}}
	cs := fake.NewSimpleClientset(mine)
	e := NewLogEnricher(cs, "node-a", "c", nil)
	deleted := make(chan string, 1)
	e.OnPodDelete(func(obj any) { deleted <- podFromDelete(obj).Name })
	defer e.Stop()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	pods, err := e.Pods()
	if err != nil || len(pods) != 1 || pods[0].Name != "web" {
		t.Fatalf("Pods = %v, %v; want [web]", pods, err)
	}
	if err := cs.CoreV1().Pods("shop").Delete(context.Background(), "web", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case name := <-deleted:
		if name != "web" {
			t.Errorf("hook got %q, want web", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the delete hook never ran")
	}
}

func TestLogEnricher_PodsBeforeStartIsAnError(t *testing.T) {
	if _, err := NewLogEnricher(fake.NewSimpleClientset(), "n", "c", nil).Pods(); err == nil {
		t.Fatal("Pods before Start returned no error")
	}
}

func TestEnrichFromPath_WithAnnotation(t *testing.T) {
	e := &LogEnricher{
		pods: map[string]*podInfo{
			"ecommerce/payment-svc-abc": {
				namespace:        "ecommerce",
				name:             "payment-svc-abc",
				service:          "payment-service",
				serviceNamespace: "ecommerce-app",
			},
		},
	}

	meta := e.EnrichFromPath("/var/log/pods/ecommerce_payment-svc-abc_uid123/payment/0.log")
	if meta == nil {
		t.Fatal("expected non-nil metadata")
	}
	if meta.ServiceNamespace != "ecommerce-app" {
		t.Errorf("service_namespace = %q, want ecommerce-app", meta.ServiceNamespace)
	}
	if meta.Service != "payment-service" {
		t.Errorf("service = %q, want payment-service", meta.Service)
	}
}

// Update hooks see a pod's changes, the start of its deletion among them.
func TestLogEnricher_UpdateHooks(t *testing.T) {
	mine := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: "shop"}, Spec: corev1.PodSpec{NodeName: "node-a"}}
	cs := fake.NewSimpleClientset(mine)
	e := NewLogEnricher(cs, "node-a", "c", nil)
	seen := make(chan string, 4)
	e.OnPodUpdate(func(obj any) {
		if p, ok := obj.(*corev1.Pod); ok && p.DeletionTimestamp != nil {
			seen <- p.Name
		}
	})
	defer e.Stop()
	if err := e.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	deleting := mine.DeepCopy()
	deleting.DeletionTimestamp = &metav1.Time{Time: time.Now()}
	if _, err := cs.CoreV1().Pods("shop").Update(context.Background(), deleting, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case name := <-seen:
		if name != "web" {
			t.Errorf("hook saw %q", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the update hook never saw the deletion start")
	}
}
