package k8s

import (
	"testing"

	ingestpb "github.com/hexcovery/api/ingest/v1"
	autoscalingv2 "k8s.io/api/autoscaling/v2"
	corev1 "k8s.io/api/core/v1"
)

func int32p(v int32) *int32 { return &v }

// Only resource-type metrics with an average-utilization figure count; pods,
// external and value-target resource metrics are skipped.
func TestHPAUtilization(t *testing.T) {
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		Spec: autoscalingv2.HorizontalPodAutoscalerSpec{Metrics: []autoscalingv2.MetricSpec{
			{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
				Name: corev1.ResourceCPU, Target: autoscalingv2.MetricTarget{AverageUtilization: int32p(70)},
			}},
			{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
				Name: corev1.ResourceMemory, Target: autoscalingv2.MetricTarget{AverageUtilization: int32p(80)},
			}},
			{Type: autoscalingv2.PodsMetricSourceType},
			{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricSource{
				Name: corev1.ResourceCPU, // a value target, no utilization: skipped
			}},
		}},
		Status: autoscalingv2.HorizontalPodAutoscalerStatus{CurrentMetrics: []autoscalingv2.MetricStatus{
			{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricStatus{
				Name: corev1.ResourceCPU, Current: autoscalingv2.MetricValueStatus{AverageUtilization: int32p(0)},
			}},
			{Type: autoscalingv2.ResourceMetricSourceType, Resource: &autoscalingv2.ResourceMetricStatus{
				Name: corev1.ResourceMemory, Current: autoscalingv2.MetricValueStatus{AverageUtilization: int32p(55)},
			}},
			{Type: autoscalingv2.ExternalMetricSourceType},
		}},
	}

	if cpu, mem := hpaTargetUtilization(hpa); num(cpu) != 70 || num(mem) != 80 {
		t.Errorf("target = cpu %v / mem %v, want 70 / 80", num(cpu), num(mem))
	}
	if cpu, mem := hpaCurrentUtilization(hpa); num(cpu) != 0 || num(mem) != 55 {
		t.Errorf("current = cpu %v / mem %v, want a measured 0 / 55", num(cpu), num(mem))
	}
}

func TestHPAUtilization_None(t *testing.T) {
	hpa := &autoscalingv2.HorizontalPodAutoscaler{}
	if cpu, mem := hpaTargetUtilization(hpa); num(cpu) != -1 || num(mem) != -1 {
		t.Errorf("target = cpu %v / mem %v, want absent / absent", num(cpu), num(mem))
	}
	if cpu, mem := hpaCurrentUtilization(hpa); num(cpu) != -1 || num(mem) != -1 {
		t.Errorf("current = cpu %v / mem %v, want absent / absent", num(cpu), num(mem))
	}
}

func TestApplyHPAConditions(t *testing.T) {
	hpa := &autoscalingv2.HorizontalPodAutoscaler{
		Status: autoscalingv2.HorizontalPodAutoscalerStatus{Conditions: []autoscalingv2.HorizontalPodAutoscalerCondition{
			{Type: autoscalingv2.AbleToScale, Status: corev1.ConditionTrue}, // not reported
			{Type: autoscalingv2.ScalingActive, Status: corev1.ConditionFalse},
			{Type: autoscalingv2.ScalingLimited, Status: corev1.ConditionTrue},
		}},
	}
	metric := &ingestpb.K8SHPAMetric{}
	applyHPAConditions(metric, hpa)

	if metric.ScalingActive || !metric.ScalingLimited {
		t.Errorf("scaling active/limited = %t/%t, want false/true", metric.ScalingActive, metric.ScalingLimited)
	}

	hpa.Status.Conditions[1].Status = corev1.ConditionTrue
	applyHPAConditions(metric, hpa)
	if !metric.ScalingActive {
		t.Error("scaling active not set after the condition turned True")
	}
}
