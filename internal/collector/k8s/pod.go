package k8s

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/cache"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/safeconv"
)

// metricBase is what every K8s metric carries about where it came from.
// deletions, when set, holds the deletion requests seen as they were made.
type metricBase struct {
	clusterID []byte
	cluster   string
	meta      MetadataConfig
	deletions *deletionRequests
}

func newMetricBase(client *Client, clusterID uuid.UUID) metricBase {
	return metricBase{clusterID: clusterID[:], cluster: client.ClusterName, meta: client.Meta}
}

// PodCollector reports the pods no node has taken yet. A scheduled pod is
// reported by the agent on its node (NodeLocalCollector), so each pod has one
// producer at a time; a pod stuck Pending is visible only from here.
type PodCollector struct {
	client   *Client
	sink     collector.Sink
	base     metricBase
	terminal *terminalOnce
}

// NewPodCollector creates a new pod collector.
func NewPodCollector(client *Client, sink collector.Sink, clusterID uuid.UUID) *PodCollector {
	return &PodCollector{client: client, sink: sink, base: newMetricBase(client, clusterID), terminal: newTerminalOnce()}
}

// Name returns the collector name.
func (c *PodCollector) Name() string {
	return "k8s:pod"
}

// Collect gathers the unscheduled pods' metrics.
func (c *PodCollector) Collect(context.Context) error {
	pods, err := c.client.Informers.Pods.List(labels.Everything())
	if err != nil {
		return fmt.Errorf("list pods: %w", err)
	}
	reportable := c.terminal.reportable(unscheduled(pods), time.Now().UnixNano())
	metrics := make([]*ingestpb.K8SPodMetric, 0, len(reportable))
	for _, r := range reportable {
		kind, name := c.client.Informers.workloadOf(r.pod)
		metrics = append(metrics, c.base.podMetric(r.pod, kind, name, r.at))
	}
	c.sink.Send(&collector.Message{K8sPods: metrics})
	return nil
}

// OnPodDelete is the cluster informer's DeleteFunc: it emits the terminal
// sample of a pod deleted before any node took it. A scheduled pod's delete is
// its node agent's to report.
func (c *PodCollector) OnPodDelete(obj any) {
	pod := podFromDelete(obj)
	if pod == nil || pod.Spec.NodeName != "" {
		return
	}
	c.terminal.forget(pod.UID)
	c.sink.Send(&collector.Message{K8sPods: []*ingestpb.K8SPodMetric{c.base.terminalPodMetric(pod)}})
}

func unscheduled(pods []*corev1.Pod) []*corev1.Pod {
	out := make([]*corev1.Pod, 0)
	for _, p := range pods {
		if p.Spec.NodeName == "" {
			out = append(out, p)
		}
	}
	return out
}

// podMetric builds a pod's metric from its API object: identity, status,
// requests and limits. Usage is the caller's to add.
func (b *metricBase) podMetric(pod *corev1.Pod, workloadType, workloadName string, timestamp int64) *ingestpb.K8SPodMetric {
	service, serviceNamespace := podAttribution(pod)
	m := &ingestpb.K8SPodMetric{
		ClusterId:         b.clusterID,
		TimestampUnixNano: timestamp,
		Cluster:           b.cluster,
		Namespace:         pod.Namespace,
		Pod:               pod.Name,
		Node:              pod.Spec.NodeName,
		Service:           service,
		ServiceNamespace:  serviceNamespace,
		WorkloadKind:      workloadType,
		WorkloadName:      workloadName,
		Phase:             podPhase(pod, b.deletions.requestedAt(pod)),
		QosClass:          string(pod.Status.QOSClass),
		ContainersTotal:   safeconv.U32(len(longRunningContainers(pod))),
		ContainersReady:   safeconv.U32(countReadyContainers(pod)),
		Restarts:          getTotalRestarts(pod),
	}
	m.Labels, m.Annotations = b.meta.forObject(pod.Labels, pod.Annotations)
	applyPodResources(m, pod)
	if pod.CreationTimestamp.Unix() > 0 {
		m.CreationTimeUnixNano = pod.CreationTimestamp.UnixNano()
	}
	if pod.Status.StartTime != nil {
		m.StartTimeUnixNano = pod.Status.StartTime.UnixNano()
	}
	return m
}

// sampleTime is when a sample of the pod is true: a finished pod's state is the
// one it ended in, so it carries the end, which a replay after an agent restart
// cannot move.
func sampleTime(pod *corev1.Pod, observed int64) int64 {
	if pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed {
		return observed
	}
	return terminalTime(pod, time.Unix(0, observed)).UnixNano()
}

// terminalTime is when the pod finished: its last container to stop, else its
// last condition change, never after now.
func terminalTime(pod *corev1.Pod, now time.Time) time.Time {
	var end time.Time
	for _, statuses := range [][]corev1.ContainerStatus{pod.Status.ContainerStatuses, pod.Status.InitContainerStatuses} {
		for i := range statuses {
			if t := statuses[i].State.Terminated; t != nil && t.FinishedAt.After(end) {
				end = t.FinishedAt.Time
			}
		}
	}
	if end.IsZero() {
		for i := range pod.Status.Conditions {
			if at := pod.Status.Conditions[i].LastTransitionTime.Time; at.After(end) {
				end = at
			}
		}
	}
	if end.IsZero() || end.After(now) {
		return now
	}
	return end
}

// terminalPodMetric is the final sample emitted when a pod's DELETE is seen: what
// its object last said, with Terminal set: the authoritative "this pod is gone",
// shown as phase "Terminated". It is stamped when the delete is seen, not when
// the pod finished: the deletion is the event. Usage is absent: nothing measures
// a pod that is gone.
func (b *metricBase) terminalPodMetric(pod *corev1.Pod) *ingestpb.K8SPodMetric {
	kind, name := workloadFromOwner(pod)
	m := b.podMetric(pod, kind, name, time.Now().UnixNano())
	m.Terminal = true
	return m
}

// phaseTerminated is Hexcovery's phase for a pod that is gone.
const phaseTerminated = "Terminated"

// podPhase is the pod's phase, except that a pod Failed only because it was
// deleted reads Terminated: Kubernetes moves a deleted pod to a terminal phase,
// Failed when a container exits non-zero, and one that ignores SIGTERM is
// killed after the grace period. A container that stopped before the deletion
// was requested failed on its own, and the pod stays Failed.
func podPhase(pod *corev1.Pod, requested time.Time) string {
	if pod.Status.Phase != corev1.PodFailed || pod.DeletionTimestamp == nil {
		return string(pod.Status.Phase)
	}
	for i := range pod.Status.ContainerStatuses {
		if t := pod.Status.ContainerStatuses[i].State.Terminated; t != nil && t.FinishedAt.Time.Before(requested) {
			return string(pod.Status.Phase)
		}
	}
	// An init container that completed exited 0 long before; one that failed
	// kept the others from ever starting.
	for i := range pod.Status.InitContainerStatuses {
		if t := pod.Status.InitContainerStatuses[i].State.Terminated; t != nil && t.ExitCode != 0 && t.FinishedAt.Time.Before(requested) {
			return string(pod.Status.Phase)
		}
	}
	return phaseTerminated
}

// deletionRequested is when the pod's deletion was requested, as its object
// says now: DeletionTimestamp is when the grace period ends. The kubelet's last
// delete, once the containers have stopped, has a grace of 0, and the API server
// moves DeletionTimestamp to that moment — so on the DELETE's object this is
// after the containers died. deletionRequests keeps the time seen earlier.
func deletionRequested(pod *corev1.Pod) time.Time {
	if pod.DeletionTimestamp == nil {
		return time.Time{}
	}
	at := pod.DeletionTimestamp.Time
	if pod.DeletionGracePeriodSeconds != nil {
		at = at.Add(-time.Duration(*pod.DeletionGracePeriodSeconds) * time.Second)
	}
	return at
}

// deletionRequests remembers when each pod's deletion was requested, as first
// seen — on the informer's update when the deletion begins, before the final
// delete rewrites it. Guarded by mu: the informer feeds it concurrently with
// Collect.
type deletionRequests struct {
	mu sync.Mutex
	at map[types.UID]time.Time
}

func newDeletionRequests() *deletionRequests { return &deletionRequests{at: map[types.UID]time.Time{}} }

// observe records a pod's deletion request the first time it is seen.
func (d *deletionRequests) observe(pod *corev1.Pod) {
	if d == nil || pod.DeletionTimestamp == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if _, ok := d.at[pod.UID]; !ok {
		d.at[pod.UID] = deletionRequested(pod)
	}
}

// requestedAt is the request first seen for the pod, else what its object says.
func (d *deletionRequests) requestedAt(pod *corev1.Pod) time.Time {
	if d != nil {
		d.mu.Lock()
		at, ok := d.at[pod.UID]
		d.mu.Unlock()
		if ok {
			return at
		}
	}
	return deletionRequested(pod)
}

func (d *deletionRequests) forget(uid types.UID) {
	if d == nil {
		return
	}
	d.mu.Lock()
	delete(d.at, uid)
	d.mu.Unlock()
}

// podFromDelete unwraps an informer delete, including the tombstone
// (DeletedFinalStateUnknown) delivered when the live delete was missed.
func podFromDelete(obj any) *corev1.Pod {
	if pod, ok := obj.(*corev1.Pod); ok {
		return pod
	}
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		if pod, ok := tombstone.Obj.(*corev1.Pod); ok {
			return pod
		}
	}
	return nil
}

// terminalOnce drops pods in a terminal phase (Succeeded/Failed) already
// reported once. Kubernetes keeps finished Job pods in the API; re-emitting them
// every scrape would keep bumping last_seen and make a done pod look freshly
// seen. The first terminal observation is kept (so the ended phase lands once).
// Guarded by mu: the informer's delete prunes it concurrently with Collect.
type terminalOnce struct {
	mu       sync.Mutex
	seen     map[types.UID]bool
	lastLive map[types.UID]int64
}

func newTerminalOnce() *terminalOnce {
	return &terminalOnce{seen: map[types.UID]bool{}, lastLive: map[types.UID]int64{}}
}

// finishedReplayWindow is how old a finished pod's end may be and still be sent.
// An older one is what a restart replays — Kubernetes keeps finished Job pods for
// days — and the server refuses samples older than 48 h; the hour less leaves
// room for a batch held through an outage.
const finishedReplayWindow = 47 * time.Hour

// reportedPod is a pod to report and the time its sample carries.
type reportedPod struct {
	pod *corev1.Pod
	at  int64
}

// reportable is the pods to report, each with its sample time. A finished
// pod's end is stamped after its last live sample: the API's status trails the
// kubelet, so the pod may have been reported Running after its containers
// stopped, and the readers take the latest sample's phase.
func (t *terminalOnce) reportable(pods []*corev1.Pod, observed int64) []reportedPod {
	out := make([]reportedPod, 0, len(pods))
	t.mu.Lock()
	defer t.mu.Unlock()
	lastLive := make(map[types.UID]int64, len(t.lastLive))
	for _, p := range pods {
		if p.Status.Phase != corev1.PodSucceeded && p.Status.Phase != corev1.PodFailed {
			lastLive[p.UID] = observed
			out = append(out, reportedPod{p, observed})
			continue
		}
		if t.seen[p.UID] {
			continue
		}
		t.seen[p.UID] = true
		at := sampleTime(p, observed)
		if observed-at > finishedReplayWindow.Nanoseconds() {
			continue
		}
		if live, ok := t.lastLive[p.UID]; ok && at <= live {
			at = live + 1
		}
		out = append(out, reportedPod{p, at})
	}
	// Only the pods listed now: one that left the list is its node's, or gone.
	t.lastLive = lastLive
	return out
}

func (t *terminalOnce) forget(uid types.UID) {
	t.mu.Lock()
	delete(t.seen, uid)
	delete(t.lastLive, uid)
	t.mu.Unlock()
}

func applyPodResources(metric *ingestpb.K8SPodMetric, pod *corev1.Pod) {
	r := readPodResources(pod)
	metric.CpuRequestsCores = r.cpuRequestsCores
	metric.MemRequestsBytes = r.memRequestsBytes
	metric.CpuLimitsCores = r.cpuLimitsCores
	metric.MemLimitsBytes = r.memLimitsBytes
}

// getTotalRestarts sums restart counts across all containers, init ones included.
func getTotalRestarts(pod *corev1.Pod) uint32 {
	var total uint32
	for i := range pod.Status.ContainerStatuses {
		total += safeconv.U32(pod.Status.ContainerStatuses[i].RestartCount)
	}
	for i := range pod.Status.InitContainerStatuses {
		total += safeconv.U32(pod.Status.InitContainerStatuses[i].RestartCount)
	}
	return total
}

// countReadyContainers counts how many containers are ready, sidecars included.
func countReadyContainers(pod *corev1.Pod) int {
	ready := 0
	for _, c := range longRunningContainers(pod) {
		if status := containerStatus(pod, c.Name); status != nil && status.Ready {
			ready++
		}
	}
	return ready
}
