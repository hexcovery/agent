package k8s

import (
	"testing"

	ingestpb "github.com/hexcovery/api/ingest/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	statsapi "k8s.io/kubelet/pkg/apis/stats/v1alpha1"
)

// Without allocatable or capacity figures the usage is still reported, the
// percentages are not.
func TestNodeMetric_NoAllocatableNoPercentages(t *testing.T) {
	cpu, ws, used := uint64(500_000_000), uint64(1<<30), uint64(10)
	summary := &statsapi.Summary{Node: statsapi.NodeStats{
		CPU:    &statsapi.CPUStats{UsageNanoCores: &cpu},
		Memory: &statsapi.MemoryStats{WorkingSetBytes: &ws},
		Fs:     &statsapi.FsStats{UsedBytes: &used},
	}}
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n"}}

	m := (&metricBase{}).nodeMetric(node, summary, 1)

	expectAll(t, "node", []expectation{
		{"cpu_used_cores", num(m.CpuUsedCores), 0.5},
		{"cpu_used_pct", num(m.CpuUsedPct), -1},
		{"mem_working_set_bytes", num(m.MemWorkingSetBytes), 1 << 30},
		{"mem_working_set_pct", num(m.MemWorkingSetPct), -1},
		{"fs_used_bytes", num(m.FsUsedBytes), 10},
		{"fs_used_pct", num(m.FsUsedPct), -1},
		{"imagefs_used_pct", num(m.ImagefsUsedPct), -1},
	})
}

// Only a True condition sets its flag; False and Unknown leave it false.
func TestApplyNodeConditions(t *testing.T) {
	node := &corev1.Node{Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
		{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
		{Type: corev1.NodeMemoryPressure, Status: corev1.ConditionFalse},
		{Type: corev1.NodeDiskPressure, Status: corev1.ConditionTrue},
		{Type: corev1.NodePIDPressure, Status: corev1.ConditionUnknown},
		{Type: corev1.NodeNetworkUnavailable, Status: corev1.ConditionTrue},
	}}}
	metric := &ingestpb.K8SNodeMetric{}
	applyNodeConditions(metric, node)

	got := [5]bool{metric.Ready, metric.MemoryPressure, metric.DiskPressure, metric.PidPressure, metric.NetworkUnavailable}
	want := [5]bool{true, false, true, false, true}
	if got != want {
		t.Errorf("conditions (ready, mem, disk, pid, net) = %v, want %v", got, want)
	}
}
