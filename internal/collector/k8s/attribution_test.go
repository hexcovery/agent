package k8s

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestPodAttribution(t *testing.T) {
	cases := []struct {
		name        string
		annotations map[string]string
		labels      map[string]string
		wantSvc     string
		wantNs      string
	}{
		{
			name:        "annotations win over labels",
			annotations: map[string]string{AnnotationService: "checkout", AnnotationServiceNamespace: "Shop"},
			labels:      map[string]string{"app": "ignored"},
			wantSvc:     "checkout", wantNs: "Shop",
		},
		{
			name:    "app label fallback for service",
			labels:  map[string]string{"app": "web"},
			wantSvc: "web", wantNs: "",
		},
		{
			name:    "app.kubernetes.io/name fallback",
			labels:  map[string]string{"app.kubernetes.io/name": "api"},
			wantSvc: "api", wantNs: "",
		},
		{
			name:    "unattributed pod",
			wantSvc: "", wantNs: "",
		},
	}
	for _, c := range cases {
		pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Annotations: c.annotations, Labels: c.labels}}
		svc, ns := podAttribution(pod)
		if svc != c.wantSvc || ns != c.wantNs {
			t.Errorf("%s: podAttribution = (%q, %q), want (%q, %q)", c.name, svc, ns, c.wantSvc, c.wantNs)
		}
	}
}
