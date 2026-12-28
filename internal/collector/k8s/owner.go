package k8s

import (
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	kindDeployment = "Deployment"
	kindReplicaSet = "ReplicaSet"
	kindJob        = "Job"
	kindCronJob    = "CronJob"
	kindPod        = "Pod"
)

// The characters of a ReplicaSet's pod-template-hash (k8s.io/apimachinery
// util/rand's alphanumerics, vowels and look-alikes removed) and the digits
// Kubernetes before 1.8 used instead.
const (
	podTemplateHashAlphabet = "bcdfghjklmnpqrstvwxz2456789"
	digits                  = "0123456789"
)

// workloadFromOwner resolves a pod's top-level workload from its owner
// reference and the controllers' naming rules, without reading the ReplicaSet
// or Job: a Deployment names its ReplicaSets <deployment>-<hash>, a CronJob its
// Jobs <cronjob>-<scheduled minute>. Datadog's ResolvePodRootOwner and New
// Relic's deploymentNameBasedOnCreator do the same, so the node agent needs no
// read on ReplicaSets or Jobs.
func workloadFromOwner(pod *corev1.Pod) (kind, name string) {
	owner := ownerOf(pod)
	if owner == nil {
		return kindPod, pod.Name
	}
	switch owner.Kind {
	case kindReplicaSet:
		if dep, ok := trimSuffix(owner.Name, podTemplateHashAlphabet, digits); ok {
			return kindDeployment, dep
		}
	case kindJob:
		if cron, ok := trimSuffix(owner.Name, digits); ok {
			return kindCronJob, cron
		}
	}
	return owner.Kind, owner.Name
}

// workloadOf resolves a pod's top-level workload from the ReplicaSet or Job
// that owns it, as the cluster agent holds both.
func (in *Informers) workloadOf(pod *corev1.Pod) (kind, name string) {
	owner := ownerOf(pod)
	if owner == nil {
		return kindPod, pod.Name
	}
	switch owner.Kind {
	case kindReplicaSet:
		rs, err := in.ReplicaSets.ReplicaSets(pod.Namespace).Get(owner.Name)
		if err == nil {
			if parent := controllerOf(rs.OwnerReferences); parent != nil && parent.Kind == kindDeployment {
				return kindDeployment, parent.Name
			}
		}
	case kindJob:
		job, err := in.Jobs.Jobs(pod.Namespace).Get(owner.Name)
		if err == nil {
			if parent := controllerOf(job.OwnerReferences); parent != nil && parent.Kind == kindCronJob {
				return kindCronJob, parent.Name
			}
		}
	}
	return owner.Kind, owner.Name
}

// ownerOf is the pod's controller, else its first owner, nil when it has none.
func ownerOf(pod *corev1.Pod) *metav1.OwnerReference {
	if owner := controllerOf(pod.OwnerReferences); owner != nil {
		return owner
	}
	if len(pod.OwnerReferences) == 0 {
		return nil
	}
	return &pod.OwnerReferences[0]
}

// controllerOf returns the owner marked as the controller, or nil.
func controllerOf(refs []metav1.OwnerReference) *metav1.OwnerReference {
	for i := range refs {
		if refs[i].Controller != nil && *refs[i].Controller {
			return &refs[i]
		}
	}
	return nil
}

// trimSuffix drops a "-<suffix>" of at least three characters drawn entirely
// from one of the alphabets.
func trimSuffix(name string, alphabets ...string) (string, bool) {
	i := strings.LastIndexByte(name, '-')
	if i <= 0 || len(name)-i-1 < 3 {
		return "", false
	}
	suffix := name[i+1:]
	for _, a := range alphabets {
		if strings.Trim(suffix, a) == "" {
			return name[:i], true
		}
	}
	return "", false
}
