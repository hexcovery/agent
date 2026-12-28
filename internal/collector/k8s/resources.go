package k8s

import (
	corev1 "k8s.io/api/core/v1"

	"github.com/hexcovery/agent/internal/safeconv"
)

// resources is a set of requests and limits; nil is one that is not set.
type resources struct {
	cpuRequestsCores *float32
	memRequestsBytes *uint64
	cpuLimitsCores   *float32
	memLimitsBytes   *uint64
}

func readResources(res *corev1.ResourceRequirements) resources {
	return resources{
		cpuRequestsCores: quantityCores(res.Requests),
		memRequestsBytes: quantityBytes(res.Requests),
		cpuLimitsCores:   unlessZero(quantityCores(res.Limits)),
		memLimitsBytes:   unlessZero(quantityBytes(res.Limits)),
	}
}

func quantityCores(list corev1.ResourceList) *float32 {
	q, ok := list[corev1.ResourceCPU]
	if !ok {
		return nil
	}
	return new(float32(q.MilliValue()) / 1000)
}

func quantityBytes(list corev1.ResourceList) *uint64 {
	q, ok := list[corev1.ResourceMemory]
	if !ok {
		return nil
	}
	return new(safeconv.U64(q.Value()))
}

// unlessZero drops a limit of 0, which the kubelet enforces as no limit.
func unlessZero[T number](limit *T) *T {
	if limit == nil || *limit == 0 {
		return nil
	}
	return limit
}

// podResources is what a pod reserves and may use. cpuLimited and memLimited
// say whether the limit holds for the whole pod: the sum of its containers'
// limits does only when every one of them has one.
type podResources struct {
	resources
	cpuLimited, memLimited bool
}

// readPodResources takes the pod's own requests and limits where it sets them,
// else the sum over the containers that run for its whole life: the regular
// ones and the sidecars.
func readPodResources(pod *corev1.Pod) podResources {
	containers := longRunningContainers(pod)
	r := podResources{cpuLimited: len(containers) > 0, memLimited: len(containers) > 0}
	for _, c := range containers {
		cr := readResources(&c.Resources)
		r.cpuRequestsCores = sum(r.cpuRequestsCores, cr.cpuRequestsCores)
		r.memRequestsBytes = sum(r.memRequestsBytes, cr.memRequestsBytes)
		r.cpuLimitsCores = sum(r.cpuLimitsCores, cr.cpuLimitsCores)
		r.memLimitsBytes = sum(r.memLimitsBytes, cr.memLimitsBytes)
		r.cpuLimited = r.cpuLimited && cr.cpuLimitsCores != nil
		r.memLimited = r.memLimited && cr.memLimitsBytes != nil
	}
	if pod.Spec.Resources == nil {
		return r
	}
	own := readResources(pod.Spec.Resources)
	r.cpuRequestsCores = firstSet(own.cpuRequestsCores, r.cpuRequestsCores)
	r.memRequestsBytes = firstSet(own.memRequestsBytes, r.memRequestsBytes)
	r.cpuLimitsCores = firstSet(own.cpuLimitsCores, r.cpuLimitsCores)
	r.memLimitsBytes = firstSet(own.memLimitsBytes, r.memLimitsBytes)
	r.cpuLimited = r.cpuLimited || own.cpuLimitsCores != nil
	r.memLimited = r.memLimited || own.memLimitsBytes != nil
	return r
}

// reservation is the requests and limits of a group of pods. A finished pod keeps
// its object but reserves nothing; one without a limit adds nothing to the limits.
type reservation struct {
	cpuRequestsCores, cpuLimitsCores float32
	memRequestsBytes, memLimitsBytes uint64
}

func (r *reservation) add(pod *corev1.Pod) {
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return
	}
	p := readPodResources(pod)
	r.cpuRequestsCores += valueOf(p.cpuRequestsCores)
	r.memRequestsBytes += valueOf(p.memRequestsBytes)
	r.cpuLimitsCores += valueOf(p.cpuLimitsCores)
	r.memLimitsBytes += valueOf(p.memLimitsBytes)
}

func longRunningContainers(pod *corev1.Pod) []*corev1.Container {
	out := make([]*corev1.Container, 0, len(pod.Spec.Containers))
	for i := range pod.Spec.Containers {
		out = append(out, &pod.Spec.Containers[i])
	}
	for i := range pod.Spec.InitContainers {
		if c := &pod.Spec.InitContainers[i]; c.RestartPolicy != nil && *c.RestartPolicy == corev1.ContainerRestartPolicyAlways {
			out = append(out, c)
		}
	}
	return out
}
