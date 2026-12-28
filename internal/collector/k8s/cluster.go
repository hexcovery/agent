package k8s

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"

	"github.com/hexcovery/agent/internal/collector"
)

// ErrLostLeadership is returned by Run when the Lease is lost while the context
// is still live. RunOrDie does not re-elect, so the caller must exit and let the
// Deployment restart the pod into a fresh election (the standard controller
// pattern) rather than sit idle collecting nothing.
var ErrLostLeadership = errors.New("cluster agent: lost leadership")

// clusterLeaseName is the coordination.k8s.io Lease the cluster agents contend
// for. Exactly one holder collects at a time.
const clusterLeaseName = "hexcovery-agent-cluster"

// ClusterAgent runs the cluster-scoped K8s collection on a single leader-elected
// agent (Datadog Cluster Agent style): it owns the K8s API watches so cluster-wide
// objects aren't collected once per node, and it watches pod DELETEs to emit an
// authoritative terminal sample.
type ClusterAgent struct {
	client       *Client
	namespace    string // where the leader-election Lease lives (the agent's own namespace)
	identity     string // unique per replica (the pod name), for the Lease
	interval     time.Duration
	podCollector *PodCollector
	collectors   []collector.Collector
	events       *EventCollector
	nodes        *NodeDeletions

	elected     chan struct{}
	electedOnce sync.Once
	lastTurn    atomic.Int64 // unix nano, 0 while not collecting
}

// Elected is closed once this replica knows who leads, itself or another.
func (ca *ClusterAgent) Elected() <-chan struct{} { return ca.elected }

// LastTurn is when the collection last moved on, zero while this replica has
// not collected: it stands by, or the Kubernetes API has not listed its objects.
func (ca *ClusterAgent) LastTurn() time.Time {
	if ns := ca.lastTurn.Load(); ns != 0 {
		return time.Unix(0, ns)
	}
	return time.Time{}
}

// NewClusterAgent wires the cluster-scoped collectors. identity must be unique per
// replica (the pod name); namespace is where the Lease is created.
func NewClusterAgent(
	client *Client, sink collector.Sink, clusterID uuid.UUID,
	namespace, identity string, interval time.Duration,
) *ClusterAgent {
	pod := NewPodCollector(client, sink, clusterID)
	return &ClusterAgent{
		client:       client,
		namespace:    namespace,
		identity:     identity,
		interval:     interval,
		podCollector: pod,
		collectors: []collector.Collector{
			NewNamespaceCollector(client, sink, clusterID),
			pod,
			NewContainerCollector(client, sink, clusterID),
			NewWorkloadCollector(client, sink, clusterID),
			NewJobCollector(client, sink, clusterID),
			NewCronJobCollector(client, sink, clusterID),
			NewHPACollector(client, sink, clusterID),
			NewPVCCollector(client, sink, clusterID),
		},
		events: NewEventCollector(client, sink, clusterID),
		nodes:  NewNodeDeletions(client, sink, clusterID),

		elected: make(chan struct{}),
	}
}

// Run contends for leadership and, while leader, collects. It returns nil once
// ctx is canceled (shutdown) and ErrLostLeadership if the Lease is lost before
// that. With the default single replica, leadership is immediate; the Lease
// makes scaling to >1 replica safe (no duplicate cluster-wide collection).
func (ca *ClusterAgent) Run(ctx context.Context) error {
	lock := &resourcelock.LeaseLock{
		LeaseMeta:  metav1.ObjectMeta{Name: clusterLeaseName, Namespace: ca.namespace},
		Client:     ca.client.Clientset.CoordinationV1(),
		LockConfig: resourcelock.ResourceLockConfig{Identity: ca.identity},
	}
	leaderelection.RunOrDie(ctx, leaderelection.LeaderElectionConfig{
		Lock:            lock,
		ReleaseOnCancel: true,
		LeaseDuration:   15 * time.Second,
		RenewDeadline:   10 * time.Second,
		RetryPeriod:     2 * time.Second,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: ca.collectWhileLeading,
			// Fires on cancellation as well as on a lost Lease; which one it
			// was is decided by runOutcome once RunOrDie returns.
			OnStoppedLeading: func() { slog.Info("cluster agent stopped leading", "identity", ca.identity) },
			OnNewLeader:      func(string) { ca.electedOnce.Do(func() { close(ca.elected) }) },
		},
	})
	return runOutcome(ctx)
}

// runOutcome tells a shutdown apart from a lost Lease after RunOrDie returns.
func runOutcome(ctx context.Context) error {
	if ctx.Err() != nil {
		return nil
	}
	return ErrLostLeadership
}

// collectWhileLeading wires the shared informers (object collectors read their
// cache; the pod informer's DeleteFunc emits the authoritative terminal sample,
// the node informer's the node's deletion), then runs the periodic collectors.
// It returns when ctx is canceled (leadership lost or shutdown). The initial LIST
// does NOT fire DeleteFunc, so existing pods and nodes aren't spuriously reported
// gone; a pod deleted while the agent was down simply stops reporting, a node is
// caught from its RemovingNode event (see NodeDeletions).
func (ca *ClusterAgent) collectWhileLeading(ctx context.Context) {
	slog.Info("cluster agent leading", "identity", ca.identity)

	in := NewInformers(ca.client.Clientset, ca.client.Namespace)
	in.OnPodDelete(ca.podCollector.OnPodDelete)
	ca.watchNodeRemovals(in)
	ca.client.Informers = in
	in.Start(ctx)
	if ctx.Err() != nil {
		return
	}

	if err := ca.events.Start(); err != nil {
		slog.Warn("cluster agent event watch failed", "err", err)
	}
	defer ca.events.Stop()

	ticker := time.NewTicker(ca.interval)
	defer ticker.Stop()
	ca.collectOnce(ctx)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ca.collectOnce(ctx)
		}
	}
}

// watchNodeRemovals reports nodes deleted while watching (the informer's DELETE)
// and before (their RemovingNode event, checked against the node list). Call it
// before the informers start.
func (ca *ClusterAgent) watchNodeRemovals(in *Informers) {
	in.OnNodeDelete(ca.nodes.OnNodeDelete)
	ca.nodes.SetNodes(in.Nodes)
	ca.events.OnEvent(ca.nodes.OnEvent)
}

// collectOnce runs every object collector once, logging (not failing on)
// per-collector errors so one flaky resource doesn't stall the rest.
func (ca *ClusterAgent) collectOnce(ctx context.Context) {
	for _, c := range ca.collectors {
		ca.lastTurn.Store(time.Now().UnixNano())
		// One collection at a time, and the metrics-server List is bounded
		// only by the context — rest.Config sets no Timeout — so a call to a
		// half-dead apiserver would hold up every collector behind it for as
		// long as TCP takes to notice. The interval is the ceiling: a slot we
		// have already missed is not worth finishing.
		collectCtx, cancel := context.WithTimeout(ctx, ca.interval)
		err := c.Collect(collectCtx)
		cancel()
		if err != nil {
			slog.Warn("cluster agent collection failed", "collector", c.Name(), "err", err)
		}
	}
}
