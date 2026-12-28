package k8s

import (
	"sync"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/identity"
)

// NodeDeletions reports nodes deleted from the cluster — by the autoscaler, an
// upgrade, by hand — so the server closes their "not reporting" alerts instead
// of keeping them open. The node is also the host its node agent reported, under
// the same NodeID.
//
// The node informer's DELETE reaches only an agent that is watching. A node
// deleted while none was (the agent restarting, or dying with the node it ran
// on) is caught from the node controller's RemovingNode event, which stays in the
// API for its TTL (an hour by default) and which the event watch of the next
// agent replays.
type NodeDeletions struct {
	sink      collector.Sink
	base      metricBase
	clusterID uuid.UUID

	mu       sync.Mutex
	nodes    corev1listers.NodeLister
	reported map[types.UID]time.Time
}

// reportedFor outlasts the event TTL: a deletion seen live also comes back as
// its RemovingNode event, by UID since a name can return as a new node.
const reportedFor = 2 * time.Hour

func NewNodeDeletions(client *Client, sink collector.Sink, clusterID uuid.UUID) *NodeDeletions {
	return &NodeDeletions{sink: sink, base: newMetricBase(client, clusterID), clusterID: clusterID,
		reported: map[types.UID]time.Time{}}
}

// SetNodes gives the synced node list a RemovingNode event is checked against.
func (d *NodeDeletions) SetNodes(nodes corev1listers.NodeLister) {
	d.mu.Lock()
	d.nodes = nodes
	d.mu.Unlock()
}

// OnNodeDelete is the node informer's DeleteFunc.
func (d *NodeDeletions) OnNodeDelete(obj any) {
	if node := nodeFromDelete(obj); node != nil {
		d.removed(node.Name, node.UID, time.Now())
	}
}

// OnEvent reports the node a RemovingNode event names, at the event's time,
// once the API no longer lists it. An event's source is whatever its author
// wrote, so what keeps others out is the namespace node events go to: only who
// may write events in "default" can report a node, and never one still listed.
func (d *NodeDeletions) OnEvent(ev *corev1.Event) {
	if ev.InvolvedObject.Kind != "Node" || ev.Reason != "RemovingNode" ||
		ev.Namespace != metav1.NamespaceDefault || ev.Source.Component != "node-controller" {
		return
	}
	d.mu.Lock()
	nodes := d.nodes
	d.mu.Unlock()
	if nodes == nil {
		return
	}
	if _, err := nodes.Get(ev.InvolvedObject.Name); !apierrors.IsNotFound(err) {
		return
	}
	d.removed(ev.InvolvedObject.Name, ev.InvolvedObject.UID, eventTime(ev))
}

func (d *NodeDeletions) removed(node string, uid types.UID, at time.Time) {
	if !d.firstReport(uid) {
		return
	}
	nodeID := identity.NodeID(d.clusterID, node)
	d.sink.Send(&collector.Message{Lifecycle: []*ingestpb.LifecycleEvent{{
		TimestampUnixNano: at.UnixNano(),
		Event:             "deleted",
		Host:              node,
		HostId:            nodeID[:],
		Cluster:           d.base.cluster,
		ClusterId:         d.base.clusterID,
		Node:              node,
	}}})
}

// firstReport records the node's deletion, false when it was already reported.
// Without a UID there is nothing to match on, and it is reported.
func (d *NodeDeletions) firstReport(uid types.UID) bool {
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	for id, at := range d.reported {
		if now.Sub(at) > reportedFor {
			delete(d.reported, id)
		}
	}
	if uid == "" {
		return true
	}
	if _, ok := d.reported[uid]; ok {
		return false
	}
	d.reported[uid] = now
	return true
}

// eventTime is when an event last happened: LastTimestamp for the core/v1
// fields; for those written through events.k8s.io the series' last occurrence,
// or EventTime for a single one.
func eventTime(ev *corev1.Event) time.Time {
	switch {
	case ev.Series != nil && !ev.Series.LastObservedTime.IsZero():
		return ev.Series.LastObservedTime.Time
	case !ev.LastTimestamp.IsZero():
		return ev.LastTimestamp.Time
	case !ev.EventTime.IsZero():
		return ev.EventTime.Time
	case !ev.FirstTimestamp.IsZero():
		return ev.FirstTimestamp.Time
	}
	return time.Now()
}

func nodeFromDelete(obj any) *corev1.Node {
	if tombstone, ok := obj.(cache.DeletedFinalStateUnknown); ok {
		obj = tombstone.Obj
	}
	node, _ := obj.(*corev1.Node)
	return node
}
