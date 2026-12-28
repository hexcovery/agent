package main

import (
	"testing"

	"github.com/google/uuid"
	"k8s.io/client-go/rest"

	"github.com/hexcovery/agent/internal/collector/collectortest"
	"github.com/hexcovery/agent/internal/collector/k8s"
	"github.com/hexcovery/agent/internal/config"
	"github.com/hexcovery/agent/internal/identity"
)

// The node agent and the cluster agent name a node with the same id: the server
// matches a node's deletion to the host by it.
func TestHostIdentity_OnANode(t *testing.T) {
	t.Setenv("NODE_NAME", "worker-1")
	clusterA, clusterB := uuid.New(), uuid.New()

	id, name := hostIdentity(clusterA)
	if name != "worker-1" || id != identity.NodeID(clusterA, "worker-1") {
		t.Errorf("got %s %q, want the NodeID of worker-1 in its cluster", id, name)
	}
	if other, _ := hostIdentity(clusterB); other == id {
		t.Error("worker-1 of another cluster has the same host id")
	}
}

func TestNeedsCluster(t *testing.T) {
	on, off := true, false
	for _, c := range []struct {
		name    string
		node    string
		enabled *bool
		want    bool
	}{
		{"plain host", "", &off, false},
		{"node with Kubernetes collection", "worker-1", &on, true},
		// The host metrics of a node still need its identity.
		{"node without Kubernetes collection", "worker-1", &off, true},
		{"Kubernetes collection outside a pod", "", &on, true},
	} {
		t.Setenv("NODE_NAME", c.node)
		cfg := &config.Config{}
		cfg.Collectors.Kubernetes.Enabled = c.enabled
		if got := needsCluster(cfg); got != c.want {
			t.Errorf("%s: needsCluster = %v, want %v", c.name, got, c.want)
		}
	}
}

// A chart older than the agent sets no HOST_IP: the node collector is skipped
// with a warning instead of dialing a kubelet at an empty address.
func TestNewNodeLocalCollector_NeedsTheDownwardAPI(t *testing.T) {
	client := &k8s.Client{RestConfig: &rest.Config{}}
	for _, c := range []struct{ node, ip string }{{"n1", ""}, {"", "10.0.0.1"}} {
		t.Setenv("HOST_IP", c.ip)
		if got := newNodeLocalCollector(&config.Config{}, client, uuid.New(), c.node, nil, &collectortest.Sink{}); got != nil {
			t.Errorf("node=%q HOST_IP=%q: collector built, want nil", c.node, c.ip)
		}
	}
}

func TestNewNodeLocalCollector_Built(t *testing.T) {
	t.Setenv("HOST_IP", "10.0.0.1")
	client := &k8s.Client{RestConfig: &rest.Config{}}
	got := newNodeLocalCollector(&config.Config{}, client, uuid.New(), "n1", k8s.NewLogEnricher(nil, "n1", "c", nil), &collectortest.Sink{})
	if got == nil {
		t.Fatal("collector not built with NODE_NAME and HOST_IP set")
	}
}
