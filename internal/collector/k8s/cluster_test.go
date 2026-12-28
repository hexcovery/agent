package k8s

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/hexcovery/agent/internal/collector/collectortest"
)

// A graceful shutdown (context canceled) is not a lost Lease: Run must return
// nil so main can flush and exit 0, instead of the pod ending in Error on
// every rollout. client-go fires OnStoppedLeading on cancellation too, so a
// handler that treats it as a lost Lease exits non-zero on every shutdown.
func TestRunReturnsNilOnShutdown(t *testing.T) {
	client := newTestClient()
	ca := NewClusterAgent(client, &collectortest.Sink{}, uuid.New(), "hexcovery", "agent-cluster-test", time.Hour)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- ca.Run(ctx) }()

	waitForLeader(t, client, "hexcovery", "agent-cluster-test")
	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run on shutdown = %v, want nil", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return after the context was canceled")
	}
}

// Both the leader and the replica standing by know the election works. A rollout
// needs the second: the new pod must be ready before the old one, which still
// holds the Lease, is stopped.
func TestElectedOnTheLeaderAndOnAStandby(t *testing.T) {
	client := newTestClient()
	run := func(name string) *ClusterAgent {
		ca := NewClusterAgent(client, &collectortest.Sink{}, uuid.New(), "hexcovery", name, time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- ca.Run(ctx) }()
		t.Cleanup(func() { cancel(); <-done })
		return ca
	}
	elected := func(ca *ClusterAgent) {
		t.Helper()
		select {
		case <-ca.Elected():
		case <-time.After(10 * time.Second):
			t.Fatalf("%s never saw a leader", ca.identity)
		}
	}

	leader := run("leader")
	waitForLeader(t, client, "hexcovery", "leader")
	elected(leader)
	standby := run("standby")
	elected(standby)

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && leader.LastTurn().IsZero() {
		time.Sleep(20 * time.Millisecond)
	}
	if leader.LastTurn().IsZero() {
		t.Error("the leader's collection never turned")
	}
	if !standby.LastTurn().IsZero() {
		t.Error("a standby collects nothing, yet its collection turned")
	}
}

// Losing the Lease while the context is live is the one case that must end
// the process: RunOrDie does not re-elect, so the caller has to exit and let
// the Deployment restart the pod into a fresh election.
func TestRunOutcome(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if err := runOutcome(canceled); err != nil {
		t.Errorf("runOutcome(canceled ctx) = %v, want nil", err)
	}
	if err := runOutcome(context.Background()); !errors.Is(err, ErrLostLeadership) {
		t.Errorf("runOutcome(live ctx) = %v, want ErrLostLeadership", err)
	}
}

// The cluster agent comes up after a node is gone from the API — it restarted, or
// it died with the node — so the node informer never sees the DELETE. The node
// controller's RemovingNode event is still in the API, and its watch reports it.
func TestClusterAgent_ReportsANodeRemovedWhileNoAgentWatched(t *testing.T) {
	cs := fake.NewSimpleClientset(&corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: "alive-node"}})
	// The real watch opens on synthetic Added events for every event still in
	// the API; this one hands them over by hand, and is closed by the test since
	// a fake watch does not end with its context.
	events := watch.NewFakeWithChanSize(2, false)
	cs.PrependWatchReactor("events", func(clienttesting.Action) (bool, watch.Interface, error) {
		return true, events, nil
	})
	client := newTestClient()
	client.Clientset = cs
	sink := &collectortest.Sink{}
	ca := NewClusterAgent(client, sink, uuid.New(), "hexcovery", "agent-cluster-test", time.Hour)

	in := NewInformers(cs, "")
	ca.watchNodeRemovals(in)
	in.Start(t.Context())
	if err := ca.events.Start(); err != nil {
		t.Fatalf("start events: %v", err)
	}
	events.Add(removingNodeEvent("gone-node", time.Now()))
	events.Add(removingNodeEvent("alive-node", time.Now()))

	deleted := map[string]bool{}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(sink.Messages()) < 3 {
		time.Sleep(10 * time.Millisecond)
	}
	ca.events.cancel()
	events.Stop()
	ca.events.Stop()
	for _, msg := range sink.Messages() {
		for _, lc := range msg.Lifecycle {
			deleted[lc.Node] = lc.Event == "deleted"
		}
	}
	if !deleted["gone-node"] {
		t.Error("the RemovingNode event of a node gone from the API never became its deletion")
	}
	if _, ok := deleted["alive-node"]; ok {
		t.Error("a node the API still lists was reported deleted")
	}
}

func waitForLeader(t *testing.T, client *Client, namespace, identity string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		lease, err := client.Clientset.CoordinationV1().Leases(namespace).Get(context.Background(), clusterLeaseName, metav1.GetOptions{})
		if err == nil && lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity == identity {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("cluster agent never acquired the Lease")
}
