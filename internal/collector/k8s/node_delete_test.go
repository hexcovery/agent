package k8s

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/hexcovery/agent/internal/collector/collectortest"
	"github.com/hexcovery/agent/internal/identity"
)

func TestNodeDeletions_EmitsDeleted(t *testing.T) {
	sink := &collectortest.Sink{}
	clusterID := uuid.New()
	d := NewNodeDeletions(newTestClient(), sink, clusterID)

	d.OnNodeDelete(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "node-a"}})

	msgs := sink.Messages()
	if len(msgs) != 1 || len(msgs[0].Lifecycle) != 1 {
		t.Fatalf("want one message with one lifecycle event, got %+v", msgs)
	}
	ev := msgs[0].Lifecycle[0]
	nodeID := identity.NodeID(clusterID, "node-a")
	if ev.Event != "deleted" || ev.Node != "node-a" || ev.Host != "node-a" ||
		uuid.UUID(ev.HostId) != nodeID || ev.Cluster != "test-cluster" || uuid.UUID(ev.ClusterId) != clusterID {
		t.Errorf("event %+v: want deleted, host = node = node-a with its NodeID, cluster test-cluster", ev)
	}
	if time.Since(time.Unix(0, ev.TimestampUnixNano)) > time.Minute {
		t.Errorf("timestamp %d is not now", ev.TimestampUnixNano)
	}
}

func TestNodeDeletions_Tombstone(t *testing.T) {
	sink := &collectortest.Sink{}
	d := NewNodeDeletions(newTestClient(), sink, uuid.New())

	d.OnNodeDelete(cache.DeletedFinalStateUnknown{Key: "n1", Obj: &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}})

	if msgs := sink.Messages(); len(msgs) != 1 || msgs[0].Lifecycle[0].Node != "n1" {
		t.Fatalf("a tombstone delete should still emit the node's deletion, got %+v", msgs)
	}
}

func TestNodeDeletions_IgnoresWhatIsNotANode(t *testing.T) {
	sink := &collectortest.Sink{}
	d := NewNodeDeletions(newTestClient(), sink, uuid.New())

	d.OnNodeDelete(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "p"}})
	d.OnNodeDelete(cache.DeletedFinalStateUnknown{Key: "x", Obj: "garbage"})

	if n := len(sink.Messages()); n != 0 {
		t.Fatalf("got %d messages, want none", n)
	}
}

func removingNodeEvent(node string, at time.Time) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: node + ".removing", Namespace: "default", UID: "uid-" + types.UID(node)},
		InvolvedObject: corev1.ObjectReference{Kind: "Node", Name: node, UID: "node-" + types.UID(node)},
		Reason:         "RemovingNode",
		Source:         corev1.EventSource{Component: "node-controller"},
		LastTimestamp:  metav1.NewTime(at),
	}
}

func nodeLister(t *testing.T, names ...string) corev1listers.NodeLister {
	t.Helper()
	indexer := cache.NewIndexer(cache.MetaNamespaceKeyFunc, cache.Indexers{})
	for _, n := range names {
		if err := indexer.Add(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: n}}); err != nil {
			t.Fatalf("index node %s: %v", n, err)
		}
	}
	return corev1listers.NewNodeLister(indexer)
}

// A node deleted while no cluster agent was watching has no DELETE to report, but
// the node controller's RemovingNode event outlives it in the API, and the event
// watch of the agent that comes up next replays it.
func TestNodeDeletions_RemovingNodeEventForAGoneNode(t *testing.T) {
	sink := &collectortest.Sink{}
	clusterID := uuid.New()
	d := NewNodeDeletions(newTestClient(), sink, clusterID)
	d.SetNodes(nodeLister(t, "still-here"))
	removedAt := time.Date(2026, 1, 15, 10, 30, 0, 0, time.UTC)

	d.OnEvent(removingNodeEvent("node-b", removedAt))

	msgs := sink.Messages()
	if len(msgs) != 1 || len(msgs[0].Lifecycle) != 1 {
		t.Fatalf("want one lifecycle event, got %+v", msgs)
	}
	ev := msgs[0].Lifecycle[0]
	nodeID := identity.NodeID(clusterID, "node-b")
	if ev.Event != "deleted" || ev.Node != "node-b" || ev.Host != "node-b" ||
		uuid.UUID(ev.HostId) != nodeID || ev.Cluster != "test-cluster" || uuid.UUID(ev.ClusterId) != clusterID {
		t.Errorf("event %+v: want deleted for node-b with its NodeID in test-cluster", ev)
	}
	if got := time.Unix(0, ev.TimestampUnixNano).UTC(); !got.Equal(removedAt) {
		t.Errorf("timestamp %s, want the event's %s: a replayed event must not move the removal to now", got, removedAt)
	}
}

// The event's word is not enough: a node the API still lists is alive, whoever
// posted the event.
func TestNodeDeletions_RemovingNodeEventForANodeStillListed(t *testing.T) {
	sink := &collectortest.Sink{}
	d := NewNodeDeletions(newTestClient(), sink, uuid.New())
	d.SetNodes(nodeLister(t, "n1"))

	d.OnEvent(removingNodeEvent("n1", time.Now()))

	if n := len(sink.Messages()); n != 0 {
		t.Fatalf("got %d messages for a node still listed, want none", n)
	}
}

func TestNodeDeletions_RemovingNodeEventWithoutTheNodeList(t *testing.T) {
	sink := &collectortest.Sink{}
	d := NewNodeDeletions(newTestClient(), sink, uuid.New())

	d.OnEvent(removingNodeEvent("n1", time.Now()))

	if n := len(sink.Messages()); n != 0 {
		t.Fatalf("got %d messages with no node list to check against, want none", n)
	}
}

func TestNodeDeletions_IgnoresOtherEvents(t *testing.T) {
	sink := &collectortest.Sink{}
	d := NewNodeDeletions(newTestClient(), sink, uuid.New())
	d.SetNodes(nodeLister(t))

	notANode := removingNodeEvent("p", time.Now())
	notANode.InvolvedObject.Kind = "Pod"
	otherReason := removingNodeEvent("n1", time.Now())
	otherReason.Reason = "NodeNotSchedulable"
	d.OnEvent(notANode)
	d.OnEvent(otherReason)

	// Anyone allowed to post events in their namespace could otherwise report
	// as deleted any host whose name is not a node of the cluster.
	otherNamespace := removingNodeEvent("bare-metal-1", time.Now())
	otherNamespace.Namespace = "team-a"
	otherSource := removingNodeEvent("bare-metal-2", time.Now())
	otherSource.Source.Component = "my-controller"
	d.OnEvent(otherNamespace)
	d.OnEvent(otherSource)

	if n := len(sink.Messages()); n != 0 {
		t.Fatalf("got %d messages, want none", n)
	}
}

// A deletion seen live arrives twice, as the informer's DELETE and as the
// RemovingNode event, and is reported once.
func TestNodeDeletions_ReportsANodeOnce(t *testing.T) {
	sink := &collectortest.Sink{}
	d := NewNodeDeletions(newTestClient(), sink, uuid.New())
	d.SetNodes(nodeLister(t))

	d.OnNodeDelete(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1", UID: "node-n1"}})
	d.OnEvent(removingNodeEvent("n1", time.Now()))

	if n := len(sink.Messages()); n != 1 {
		t.Fatalf("got %d messages for one deletion, want 1", n)
	}
}

// A name can come back as a new node; its deletion is a new one.
func TestNodeDeletions_ReusedNameIsANewNode(t *testing.T) {
	sink := &collectortest.Sink{}
	d := NewNodeDeletions(newTestClient(), sink, uuid.New())

	d.OnNodeDelete(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1", UID: "first"}})
	d.OnNodeDelete(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-1", UID: "second"}})

	if n := len(sink.Messages()); n != 2 {
		t.Fatalf("got %d messages for two nodes named worker-1, want 2", n)
	}
}

func TestEventTime_FallsBackFromLastTimestamp(t *testing.T) {
	last := time.Date(2026, 1, 15, 10, 0, 0, 0, time.UTC)
	first := last.Add(-time.Minute)
	micro := last.Add(time.Second)
	cases := []struct {
		name string
		ev   corev1.Event
		want time.Time
	}{
		{"last timestamp", corev1.Event{LastTimestamp: metav1.NewTime(last), FirstTimestamp: metav1.NewTime(first)}, last},
		{"series event time", corev1.Event{EventTime: metav1.NewMicroTime(micro), FirstTimestamp: metav1.NewTime(first)}, micro},
		{"first timestamp", corev1.Event{FirstTimestamp: metav1.NewTime(first)}, first},
	}
	for _, c := range cases {
		if got := eventTime(&c.ev); !got.Equal(c.want) {
			t.Errorf("%s: got %s, want %s", c.name, got, c.want)
		}
	}
	if got := eventTime(&corev1.Event{}); time.Since(got) > time.Minute {
		t.Errorf("an event with no time should read as now, got %s", got)
	}
}

// The informer wiring: a node deleted through the API reaches the handler.
func TestInformers_OnNodeDelete(t *testing.T) {
	node := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "n1"}}
	clientset := fake.NewSimpleClientset(node)
	in := NewInformers(clientset, "")
	deleted := make(chan string, 1)
	in.OnNodeDelete(func(obj any) {
		if n, ok := obj.(*corev1.Node); ok {
			deleted <- n.Name
		}
	})
	in.Start(t.Context())

	if err := clientset.CoreV1().Nodes().Delete(context.Background(), "n1", metav1.DeleteOptions{}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	select {
	case name := <-deleted:
		if name != "n1" {
			t.Errorf("deleted %q, want n1", name)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the node delete never reached the handler")
	}
}
