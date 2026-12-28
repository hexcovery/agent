package k8s

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	statsapi "k8s.io/kubelet/pkg/apis/stats/v1alpha1"

	ingestpb "github.com/hexcovery/api/ingest/v1"
)

func container(cpuReq, memReq, cpuLim, memLim string) corev1.Container {
	c := corev1.Container{Resources: corev1.ResourceRequirements{
		Requests: corev1.ResourceList{}, Limits: corev1.ResourceList{},
	}}
	c.Resources.Requests[corev1.ResourceCPU] = resource.MustParse(cpuReq)
	c.Resources.Requests[corev1.ResourceMemory] = resource.MustParse(memReq)
	c.Resources.Limits[corev1.ResourceCPU] = resource.MustParse(cpuLim)
	c.Resources.Limits[corev1.ResourceMemory] = resource.MustParse(memLim)
	return c
}

// A pod's figure is the sum over its containers — not the first, not the
// largest.
func TestPodResourcesSumEveryContainer(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{
		container("100m", "128Mi", "200m", "256Mi"),
		container("250m", "64Mi", "500m", "128Mi"),
	}}}

	var m ingestpb.K8SPodMetric
	applyPodResources(&m, pod)

	if m.GetCpuRequestsCores() != 0.35 {
		t.Errorf("cpu requests = %v, want 0.35", m.GetCpuRequestsCores())
	}
	if m.GetCpuLimitsCores() != 0.7 {
		t.Errorf("cpu limits = %v, want 0.7", m.GetCpuLimitsCores())
	}
	if want := uint64(192 << 20); m.GetMemRequestsBytes() != want {
		t.Errorf("mem requests = %d, want %d", m.GetMemRequestsBytes(), want)
	}
	if want := uint64(384 << 20); m.GetMemLimitsBytes() != want {
		t.Errorf("mem limits = %d, want %d", m.GetMemLimitsBytes(), want)
	}
}

// A container reports its own request, never a running total: the same numbers
// summed at pod level are assigned here.
func TestContainerResourcesAreItsOwn(t *testing.T) {
	c := container("250m", "64Mi", "500m", "128Mi")

	var m ingestpb.K8SContainerMetric
	m.CpuRequestsCores = new(float32(99)) // a previous value must be replaced, not added to
	applyContainerResources(&m, &c.Resources)

	if m.GetCpuRequestsCores() != 0.25 {
		t.Errorf("cpu requests = %v, want 0.25 (assigned, not accumulated)", m.GetCpuRequestsCores())
	}
	if want := uint64(64 << 20); m.GetMemRequestsBytes() != want {
		t.Errorf("mem requests = %d, want %d", m.GetMemRequestsBytes(), want)
	}
}

func TestReadPodResources(t *testing.T) {
	always := corev1.ContainerRestartPolicyAlways
	limited := container("100m", "128Mi", "200m", "256Mi")
	sidecar := container("50m", "32Mi", "100m", "64Mi")
	sidecar.RestartPolicy = &always
	setup := container("4", "4Gi", "4", "4Gi") // runs before the others, never beside them
	noLimits := corev1.Container{Resources: corev1.ResourceRequirements{Requests: limited.Resources.Requests}}
	zeroLimit := container("100m", "128Mi", "0", "0")
	podLevel := container("1", "1Gi", "2", "2Gi").Resources

	type want struct {
		cpuRequests, cpuLimits, memLimits float64
		limited                           bool
	}
	tests := []struct {
		name string
		spec corev1.PodSpec
		want want
	}{
		{"every container has a limit", corev1.PodSpec{Containers: []corev1.Container{limited, limited}}, want{0.2, 0.4, 512 << 20, true}},
		{"a sidecar counts, a setup container does not",
			corev1.PodSpec{Containers: []corev1.Container{limited}, InitContainers: []corev1.Container{setup, sidecar}},
			want{0.15, 0.3, 320 << 20, true}},
		{"one container without a limit", corev1.PodSpec{Containers: []corev1.Container{limited, noLimits}}, want{0.2, 0.2, 256 << 20, false}},
		{"a limit of 0 is no limit", corev1.PodSpec{Containers: []corev1.Container{zeroLimit}}, want{0.1, -1, -1, false}},
		{"nothing set", corev1.PodSpec{Containers: []corev1.Container{{}}}, want{-1, -1, -1, false}},
		{"the pod's own win", corev1.PodSpec{Containers: []corev1.Container{noLimits}, Resources: &podLevel}, want{1, 2, 2 << 30, true}},
		{"the pod sets only its limits", corev1.PodSpec{Containers: []corev1.Container{noLimits},
			Resources: &corev1.ResourceRequirements{Limits: podLevel.Limits}}, want{0.1, 2, 2 << 30, true}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := readPodResources(&corev1.Pod{Spec: tt.spec})
			expectAll(t, "pod", []expectation{
				{"cpu requests", num(r.cpuRequestsCores), tt.want.cpuRequests},
				{"cpu limits", num(r.cpuLimitsCores), tt.want.cpuLimits},
				{"mem limits", num(r.memLimitsBytes), tt.want.memLimits},
			})
			if r.cpuLimited != tt.want.limited || r.memLimited != tt.want.limited {
				t.Errorf("limited = cpu %t mem %t, want %t", r.cpuLimited, r.memLimited, tt.want.limited)
			}
		})
	}
}

// The percentages of the limit need a limit that holds for the whole pod: with
// one on some containers only, the sum is reported and the percentages are not.
func TestApplyPodStats_LimitPercentages(t *testing.T) {
	ps := &statsapi.PodStats{
		CPU:    &statsapi.CPUStats{UsageNanoCores: new(uint64(50_000_000))},
		Memory: &statsapi.MemoryStats{UsageBytes: new(uint64(128 << 20)), WorkingSetBytes: new(uint64(64 << 20))},
	}
	limited := container("100m", "128Mi", "200m", "256Mi")
	for _, tt := range []struct {
		name                  string
		containers            []corev1.Container
		cpu, used, workingSet float64
	}{
		{"limited", []corev1.Container{limited}, 25, 50, 25},
		{"partly limited", []corev1.Container{limited, {}}, -1, -1, -1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			pod := &corev1.Pod{Spec: corev1.PodSpec{Containers: tt.containers}}
			var m ingestpb.K8SPodMetric
			applyPodResources(&m, pod)
			applyPodStats(&m, ps, readPodResources(pod))
			expectAll(t, "pod", []expectation{
				{"mem_limits_bytes", num(m.MemLimitsBytes), 256 << 20},
				{"cpu_used_limits_pct", num(m.CpuUsedLimitsPct), tt.cpu},
				{"mem_used_limits_pct", num(m.MemUsedLimitsPct), tt.used},
				{"mem_working_set_limits_pct", num(m.MemWorkingSetLimitsPct), tt.workingSet},
			})
		})
	}
}
