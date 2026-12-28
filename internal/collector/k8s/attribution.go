package k8s

import corev1 "k8s.io/api/core/v1"

// podAttribution resolves a pod's Project attribution — its service + service
// namespace — from the hexcovery.com/service + hexcovery.com/service-namespace
// annotations, with the service falling back to the app label (common convention).
// A pod belongs to exactly one service/namespace, so both the log enricher and the
// pod-metrics collector stamp it the same way.
func podAttribution(pod *corev1.Pod) (service, serviceNamespace string) {
	service = pod.Annotations[AnnotationService]
	if service == "" {
		service = pod.Labels["app"]
		if service == "" {
			service = pod.Labels["app.kubernetes.io/name"]
		}
	}
	return service, pod.Annotations[AnnotationServiceNamespace]
}
